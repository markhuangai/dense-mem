package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

const recallControlKey = "RECALL_MULTI_HOP_ENABLED"

type verifiedHopControl struct {
	origin, token    string
	settingsRevision string
	rerankAdmission  *verifiedRerankAdmission
	expected         bool
}

// The ordinary runner proves its own host-side DB URL. Before allowing an
// administrative write, also bind the *application's* DB to the same owned
// postgres container. This branch only applies to immutable protected preview jobs.
func bindHopControl(m evalharness.Manifest, setting func(string) string, app, pg runtimeContainer, network runtimeNetwork, volume runtimeVolume) (*verifiedHopControl, error) {
	refused := errors.New("hop control target or disposable database could not be verified")
	// Docker resolves these Path/Args when creating the actual container.
	// The pinned image name alone doesn't attest its working startup command:
	// require the preview Dockerfile command and the workflow's scoring DB command.
	if app.Path != "/app/docker-entrypoint.sh" || !slices.Equal(app.Args, []string{"/app/server"}) ||
		pg.Path != "seed-postgres-entrypoint.sh" || !slices.Equal(pg.Args, []string{"postgres", "-c", "max_connections=100"}) {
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
	var rerankAdmission *verifiedRerankAdmission
	requiresRerank := m.RecallTrial == rerankwire.Trial
	if requiresRerank {
		if len(app.Mounts) != 2 {
			return nil, refused
		}
		var err error
		rerankAdmission, err = bindRerankAdmission(m, setting, app)
		if err != nil {
			return nil, err
		}
	}
	if len(pg.Mounts) != 1 || (!requiresRerank && (len(app.Mounts) != 1 || app.Mounts[0].Destination != "/run/dense-mem-recall.json")) {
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
	return &verifiedHopControl{rerankAdmission: rerankAdmission, origin: origin, token: token, expected: m.Strategy == "generation_hop" || m.Strategy == rerankwire.StrategyDecisionHop}, nil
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
	if command != "run" || m.Operation != "run" || (m.RecallTrial != "hop" && m.RecallTrial != rerankwire.Trial) {
		return nil
	}
	if target == nil {
		return errors.New("verified hop control target is missing")
	}
	target.settingsRevision = ""
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Only direct, fixed loopback requests. Do not inherit proxy settings, follow
	// redirects, or reuse a connection that might transparently retry the GET.
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8192}
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer tr.CloseIdleConnections()
	type action struct{ method, section, body string }
	value := strconv.FormatBool(target.expected)
	recall := `{"items":[{"key":"` + recallControlKey + `","value":"` + value + `"}]}`
	actions := []action{{http.MethodPatch, "recall", recall}, {http.MethodGet, "recall", ""}}
	if m.RecallTrial == rerankwire.Trial {
		if target.rerankAdmission == nil || !m.RerankBinding.ValidFor(m.WorkflowRunID, m.SourceRevision) {
			return errors.New("verified rerank job binding missing")
		}
		type entry struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		var items []entry
		for _, p := range rerankPreferences {
			items = append(items, entry{p.key, strconv.FormatBool(p.enabled)})
		}
		payload, err := json.Marshal(map[string]any{"items": items})
		if err != nil {
			return errors.New("cannot encode Decision preferences")
		}
		// Independent GETs follow both PATCHes, so both states must coexist.
		actions = []action{{http.MethodPatch, "decisions", string(payload)}, {http.MethodPatch, "recall", recall},
			{http.MethodGet, "decisions", ""}, {http.MethodGet, "recall", ""}}
	}
	var readbackRevision string
	for _, op := range actions {
		var body io.Reader
		if op.method == http.MethodPatch {
			body = strings.NewReader(op.body)
		}
		req, err := http.NewRequestWithContext(ctx, op.method, target.origin+"/control/api/config/"+op.section, body)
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
		ok := resp.StatusCode == http.StatusOK
		if ok {
			const limit = 16384
			raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
			ok = err == nil && len(raw) <= limit
			if ok {
				if op.section == "recall" {
					ok = verifyRecallProjection(bytes.NewReader(raw), target.expected)
				} else {
					ok = verifyDecisionProjection(bytes.NewReader(raw))
				}
			}
			if ok && m.RecallTrial == rerankwire.Trial && op.method == http.MethodGet {
				var projection struct {
					Data struct {
						Updated string `json:"update_time"`
					} `json:"data"`
				}
				ok = json.Unmarshal(raw, &projection) == nil && validRecallControlTime(projection.Data.Updated, true)
				if op.section == "decisions" {
					readbackRevision = projection.Data.Updated
				} else {
					ok = ok && readbackRevision == projection.Data.Updated
				}
			}
		}
		_ = resp.Body.Close()
		if !ok {
			return errors.New("hop control " + op.method + " did not confirm the expected committed setting: " + op.section)
		}
	}
	if m.RecallTrial == rerankwire.Trial {
		if err := target.rerankAdmission.publish(ctx, readbackRevision); err != nil {
			return err
		}
		target.settingsRevision = readbackRevision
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

var rerankPreferences = []struct {
	key, field string
	enabled    bool
}{
	{domain.AppConfigDecisionDeduplication, "deduplication", false},
	{domain.AppConfigDecisionSecurity, "security_review", false},
	{domain.AppConfigDecisionConflict, "conflict_review", false},
	{domain.AppConfigDecisionReranking, "recall_reranking", true},
	{domain.AppConfigDecisionTopicAssignment, "topic_assignment", false},
	{domain.AppConfigDecisionCommunityPlacement, "community_placement", false},
}

// A missing false and a default fallback are both incompatible. Verify the
// exact persisted settings, their effective projection and the pinned limits.
// The caller never includes the protected response in an error.
func verifyDecisionProjection(r io.Reader) bool {
	var envelope map[string]any
	if jsonstrict.Decode(r, &envelope, 16384) != nil || len(envelope) != 1 {
		return false
	}
	data, _ := envelope["data"].(map[string]any)
	eff, _ := data["effective"].(map[string]any)
	items, _ := data["items"].([]any)
	provider, _ := eff["provider"].(map[string]any)
	if len(data) != 3 || !validRecallControlTime(data["update_time"], true) || len(eff) != 7 ||
		eff["revision"] != data["update_time"] || eff["stale"] != false || !validRecallControlTime(eff["last_verified_at"], false) ||
		len(provider) != 6 || provider["configured"] != true || provider["provider"] != rerankwire.DecisionProvider ||
		provider["model"] != rerankwire.DecisionModel || provider["max_input_tokens"] != float64(rerankwire.DecisionInputTokens) ||
		provider["max_question_input_tokens"] != float64(rerankwire.DecisionQuestionTokens) || provider["long_context_enabled"] != false ||
		len(items) != len(rerankPreferences)+2 {
		return false
	}
	actual := make(map[string]map[string]any, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		k, ok := item["key"].(string)
		if !ok || len(item) != 5 || actual[k] != nil {
			return false
		}
		actual[k] = item
	}
	for _, p := range rerankPreferences {
		item := actual[p.key]
		v := strconv.FormatBool(p.enabled)
		if item["value"] != v || item["effective_value"] != v || item["source"] != "override" || !validRecallControlTime(item["updated_at"], false) {
			return false
		}
		for _, k := range []string{"effective", "preferences", "overrides"} {
			set, _ := eff[k].(map[string]any)
			if len(set) != len(rerankPreferences) || set[p.field] != (k == "overrides" || p.enabled) {
				return false
			}
		}
	}
	for _, limit := range []struct {
		key    string
		tokens int
	}{
		{domain.AppConfigDecisionMaxInputTokens, rerankwire.DecisionInputTokens},
		{domain.AppConfigDecisionMaxQuestionInputTokens, rerankwire.DecisionQuestionTokens},
	} {
		item := actual[limit.key]
		v := strconv.Itoa(limit.tokens)
		if item["effective_value"] != v || !(item["source"] == "default" && item["value"] == "" || item["source"] == "override" && item["value"] == v && validRecallControlTime(item["updated_at"], false)) {
			return false
		}
	}
	return true
}
