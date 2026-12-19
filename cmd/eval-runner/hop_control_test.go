package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

type hopTargetFixture struct {
	m         evalharness.Manifest
	app, pg   runtimeContainer
	net       runtimeNetwork
	volume    runtimeVolume
	volumeErr error
	env       map[string]string
}

func hopTarget(t *testing.T, policy, origin string) *hopTargetFixture {
	t.Helper()
	m, app, _ := syntheticHopRuntime(t, policy)
	m.Operation, m.WorkflowRunID, m.Condition = "run", "42", "off"
	prefix := "densemem-eval-" + m.RunID
	token := strings.Repeat("A", 43) // synthetic 32-byte base64url workflow credential
	env := map[string]string{"EVAL_SERVER_CONTAINER": prefix + "-server", "EVAL_MCP_URL": "http://127.0.0.1:10080",
		"EVAL_CONTROL_URL": origin, "EVAL_CONTROL_TOKEN": token, "EVAL_DATABASE_PASSWORD": "synthetic-pg",
		"EVAL_DATABASE_URL":           "postgres://densemem:synthetic-pg@127.0.0.1:15432/densemem?sslmode=disable",
		"DENSE_MEM_EVAL_VERIFIER_URL": "example", "DENSE_MEM_EVAL_EMBED_URL": "example"}
	var pg runtimeContainer
	// Mirror Docker inspect's resolved command fields, not the image defaults.
	require.NoError(t, json.Unmarshal([]byte(`{"Path":"/app/docker-entrypoint.sh","Args":["/app/server"]}`), &app))
	require.NoError(t, json.Unmarshal([]byte(`{"Path":"seed-postgres-entrypoint.sh","Args":["postgres","-c","max_connections=100"]}`), &pg))
	var network runtimeNetwork
	require.NoError(t, json.Unmarshal([]byte(`{"Id":"network","Containers":{},"Labels":{}}`), &network))
	network.Name = prefix + "-network"
	network.Labels["io.dense-mem.eval.run"] = m.RunID
	for role, c := range map[string]*runtimeContainer{"server": &app, "postgres": &pg} {
		ip := "172.30.0.2"
		if role == "server" {
			ip = "172.30.0.3"
		}
		c.ID, c.State.Running = role, true
		c.Config.Labels = map[string]string{"io.dense-mem.eval.run": m.RunID}
		ep := &runtimeEndpoint{NetworkID: "network", EndpointID: role + "-ep", IPAddress: ip}
		if role == "postgres" {
			ep.Aliases = []string{"postgres"}
		}
		c.NetworkSettings.Networks = map[string]*runtimeEndpoint{network.Name: ep}
		network.Containers[role] = struct{ Name, EndpointID, IPv4Address string }{prefix + "-" + role, ep.EndpointID, ip + "/24"}
		c.Config.Env = append(c.Config.Env, "POSTGRES_USER=densemem", "POSTGRES_DB=densemem", "POSTGRES_PASSWORD=synthetic-pg")
	}
	app.Config.Image, pg.Config.Image = m.Image, m.SeedImage
	u, err := url.Parse(origin)
	require.NoError(t, err)
	app.NetworkSettings.Ports = map[string][]struct{ HostIP, HostPort string }{"8080/tcp": {{"127.0.0.1", "10080"}}, "8090/tcp": {{"127.0.0.1", u.Port()}}}
	pg.NetworkSettings.Ports = map[string][]struct{ HostIP, HostPort string }{"5432/tcp": {{"127.0.0.1", "15432"}}}
	app.Config.Env = append(app.Config.Env, "POSTGRES_HOST=postgres", "POSTGRES_PORT=5432", "POSTGRES_SSLMODE=disable", "CONTROL_HTTP_ADDR=:8090", "CONTROL_PORTAL_TOKEN="+token)
	volume := runtimeVolume{Name: prefix + "-postgres", Driver: "local", Scope: "local", Mountpoint: "/synthetic/default-volume",
		Labels: map[string]string{"io.dense-mem.eval.run": m.RunID}}
	pg.Mounts = []runtimeMount{{Type: "volume", Name: volume.Name, Driver: "local", Source: volume.Mountpoint, Destination: "/var/lib/postgresql", RW: true}}
	return &hopTargetFixture{m: m, app: app, pg: pg, net: network, volume: volume, env: env}
}

func (f *hopTargetFixture) verify() (*verifiedHopControl, error) {
	return verifyRuntimeTargets(f.m, func(k string) string { return f.env[k] }, f.app, f.pg, f.net, func(name string) (runtimeVolume, error) {
		if name != "densemem-eval-"+f.m.RunID+"-postgres" {
			return runtimeVolume{}, errors.New("unexpected volume lookup")
		}
		return f.volume, f.volumeErr
	})
}

func TestHopControlRefusesBeforeAnyPortalRequestWithoutOwnedTargets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("portal called before proof")
		w.WriteHeader(500)
	}))
	defer srv.Close()
	for label, change := range map[string]func(*hopTargetFixture){
		"control-url":        func(f *hopTargetFixture) { f.env["EVAL_CONTROL_URL"] += "/elsewhere" },
		"control-credential": func(f *hopTargetFixture) { f.env["EVAL_CONTROL_TOKEN"] = strings.Repeat("B", 42) + "A" },
		"published-port":     func(f *hopTargetFixture) { f.app.NetworkSettings.Ports["8090/tcp"][0].HostIP = "0.0.0.0" },
		"wrong-postgres-host": func(f *hopTargetFixture) {
			f.app.Config.Env = slices.DeleteFunc(f.app.Config.Env, func(v string) bool { return v == "POSTGRES_HOST=postgres" })
			f.app.Config.Env = append(f.app.Config.Env, "POSTGRES_HOST=unrelated")
		},
		"duplicate-bind":    func(f *hopTargetFixture) { f.app.Config.Env = append(f.app.Config.Env, "POSTGRES_HOST=postgres") },
		"database-dsn":      func(f *hopTargetFixture) { f.app.Config.Env = append(f.app.Config.Env, "POSTGRES_DSN=some-other-db") },
		"database-dsn-file": func(f *hopTargetFixture) { f.app.Config.Env = append(f.app.Config.Env, "POSTGRES_DSN_FILE=/tmp/other") },
		"postgres-service":  func(f *hopTargetFixture) { f.app.Config.Env = append(f.app.Config.Env, "PGSERVICE=other") },
		"yaml-override": func(f *hopTargetFixture) {
			f.app.Config.Env = append(f.app.Config.Env, "DENSE_MEM_CONFIG_FILE=/tmp/other")
		},
		"disposable-credential": func(f *hopTargetFixture) { f.pg.Config.Env = append(f.pg.Config.Env, "POSTGRES_PASSWORD=other") },
		"postgres-member":       func(f *hopTargetFixture) { delete(f.net.Containers, f.pg.ID) },
		"network-endpoint":      func(f *hopTargetFixture) { f.pg.NetworkSettings.Networks[f.net.Name].EndpointID = "different" },
		"network-ip":            func(f *hopTargetFixture) { f.pg.NetworkSettings.Networks[f.net.Name].IPAddress = "172.30.0.11" },
		"unbound-db-alias":      func(f *hopTargetFixture) { f.pg.NetworkSettings.Networks[f.net.Name].Aliases = nil },
		"ambiguous-db-alias":    func(f *hopTargetFixture) { f.app.NetworkSettings.Networks[f.net.Name].Aliases = []string{"postgres"} },
		"alternate-network":     func(f *hopTargetFixture) { f.app.NetworkSettings.Networks["extra"] = &runtimeEndpoint{} },
		"unexpected-hosts":      func(f *hopTargetFixture) { f.app.HostConfig.ExtraHosts = []string{"postgres:172.30.0.11"} },
		"volume":                func(f *hopTargetFixture) { f.pg.Mounts[0].Name = "different" },
		"network-owner":         func(f *hopTargetFixture) { f.net.Labels["io.dense-mem.eval.run"] = "other" },
		"server-image":          func(f *hopTargetFixture) { f.app.Config.Image = "different" },
		"binding-digest": func(f *hopTargetFixture) {
			f.app.Config.Env = slices.DeleteFunc(f.app.Config.Env, func(s string) bool { return strings.HasPrefix(s, "DENSE_MEM_EVAL_BINDING_SHA256=") })
		},
		"binding-mount": func(f *hopTargetFixture) { f.app.Mounts[0].RW = true },
		"budget": func(f *hopTargetFixture) {
			f.app.Config.Env = append(f.app.Config.Env, "AI_VERIFIER_MAX_INPUT_TOKENS=1")
		},

		"volume-inspect-unavailable": func(f *hopTargetFixture) { f.volumeErr = errors.New("synthetic-do-not-publish-inspect-detail") },
		"missing-volume-owner":       func(f *hopTargetFixture) { f.volume.Labels = nil },
		"wrong-volume-owner":         func(f *hopTargetFixture) { f.volume.Labels["io.dense-mem.eval.run"] = "unrelated" },
		"wrong-volume-name":          func(f *hopTargetFixture) { f.volume.Name = "unrelated" },
		"wrong-volume-driver":        func(f *hopTargetFixture) { f.volume.Driver = "different" },
		"wrong-volume-scope":         func(f *hopTargetFixture) { f.volume.Scope = "different" },
		"unexpected-volume-option":   func(f *hopTargetFixture) { f.volume.Options = map[string]string{"synthetic-option": "disallowed"} },
		"missing-mount-source":       func(f *hopTargetFixture) { f.pg.Mounts[0].Source = "" },
		"mismatched-mount-source":    func(f *hopTargetFixture) { f.pg.Mounts[0].Source = "/synthetic-do-not-publish-inspect-detail" },
		"wrong-mount-driver":         func(f *hopTargetFixture) { f.pg.Mounts[0].Driver = "different" },
		"readonly-mount":             func(f *hopTargetFixture) { f.pg.Mounts[0].RW = false },

		"missing-server-launch-path": func(f *hopTargetFixture) { f.app.Path = "" },
		"changed-server-launch-path": func(f *hopTargetFixture) { f.app.Path = "not-the-inspected-entrypoint" },
		"missing-server-launch-args": func(f *hopTargetFixture) { f.app.Args = nil },
		"extra-server-launch-arg":    func(f *hopTargetFixture) { f.app.Args = append(f.app.Args, "unexpected") },
		"missing-seed-launch-path":   func(f *hopTargetFixture) { f.pg.Path = "" },
		"changed-seed-launch-path":   func(f *hopTargetFixture) { f.pg.Path = "not-the-inspected-seed-entrypoint" },
		"missing-seed-launch-args":   func(f *hopTargetFixture) { f.pg.Args = nil },
		"changed-seed-launch-args":   func(f *hopTargetFixture) { f.pg.Args[2] = "max_connections=101" },
	} {
		t.Run(label, func(t *testing.T) {
			f := hopTarget(t, "single", srv.URL)
			target, err := f.verify()
			require.NoError(t, err)
			require.NotNil(t, target)
			change(f)
			target, err = f.verify()
			require.Error(t, err)
			require.NotContains(t, err.Error(), "synthetic-do-not-publish-inspect-detail")
			require.Nil(t, target)
			require.Error(t, prepareHopControl(t.Context(), "run", f.m, target))
		})
	}
}

func TestHopControlNotPartOfHistoricalOrNonscoringCommands(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("ordinary operation contacted new portal route") }))
	defer srv.Close()
	f := hopTarget(t, "single", srv.URL)
	target, err := f.verify()
	require.NoError(t, err)
	for _, command := range []string{"validate", "recover", "prepare", "bootstrap", "verify-seed"} {
		require.NoError(t, prepareHopControl(t.Context(), command, f.m, target))
	}
	for _, trial := range []string{"", "split"} {
		f.m.RecallTrial = trial
		require.NoError(t, prepareHopControl(t.Context(), "run", f.m, target))
	}
}

func TestHopControlWritesAndIndependentlyVerifiesBothAdmittedCells(t *testing.T) {
	for _, policy := range []string{"single", "multi_turn"} {
		t.Run(policy, func(t *testing.T) {
			expected := policy == "single"
			value := strconv.FormatBool(expected)
			events := make(chan string, 3)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RequestURI() != "/control/api/config/recall" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("A", 43) {
					t.Error("incorrect route or token")
				}
				if r.Method == http.MethodPatch {
					body, _ := io.ReadAll(io.LimitReader(r.Body, 1024))
					if string(body) != `{"items":[{"key":"RECALL_MULTI_HOP_ENABLED","value":"`+value+`"}]}` || r.Header.Get("Content-Type") != "application/json" {
						t.Error("incorrect PATCH payload")
					}
				}
				events <- r.Method
				_, _ = io.WriteString(w, syntheticRecallProjection(expected))
			}))
			defer srv.Close()
			f := hopTarget(t, policy, srv.URL)
			target, err := f.verify()
			require.NoError(t, err)
			f.env["EVAL_CONTROL_URL"], f.env["EVAL_CONTROL_TOKEN"] = "http://example.invalid", "changed"
			require.NoError(t, prepareHopControl(t.Context(), "run", f.m, target))
			require.Len(t, events, 2)
			require.Equal(t, "PATCH", <-events)
			require.Equal(t, "GET", <-events)
		})
	}
}

func syntheticRecallProjection(value bool) string {
	return fmt.Sprintf(`{"data":{"update_time":"2026-12-18T06:00:00.123456789Z","invalid_stored_value":false,"effective":{"multi_hop_enabled":%t},"items":[{"key":"RECALL_MULTI_HOP_ENABLED","value":"%t","effective_value":"%t","updated_at":"2026-12-18T06:00:00.123457Z"}]}}`, value, value, value)
}

func TestHopControlAcceptsProductionRevisionFormats(t *testing.T) {
	// The settings service writes this UTC revision form; PostgreSQL emits
	// the separate item timestamp through the strict Go time JSON serializer.
	now := time.Date(2026, 12, 18, 6, 0, 0, 123456789, time.UTC)
	item := time.Date(2026, 12, 18, 11, 30, 0, 123457000, time.FixedZone("", 5*3600+30*60))
	itemText, err := item.MarshalText()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, revision string
		want           bool
	}{
		{"changed service write", now.UTC().Format(time.RFC3339Nano), true},
		{"no-op keeps exact migration revision", "2026-12-18T06:00:00.123400Z", true},
		{"no-op keeps whole-second migration revision", "2026-12-18T06:00:00.000000Z", true},
		{"no arbitrary trailing zeroes", "2026-12-18T06:00:00.1200Z", false},
		{"numeric UTC alias is not the stored format", "2026-12-18T06:00:00+00:00", false},
		{"numeric local offset is not a UTC revision", "2026-12-18T06:00:00+05:30", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			good := syntheticRecallProjection(false)
			good = strings.Replace(good, "2026-12-18T06:00:00.123456789Z", tc.revision, 1)
			good = strings.Replace(good, "2026-12-18T06:00:00.123457Z", string(itemText), 1)
			require.Equal(t, tc.want, verifyRecallProjection(strings.NewReader(good), false))
		})
	}
}

func TestHopControlRejectsUnconfirmedReadbacksWithoutRetry(t *testing.T) {
	good := syntheticRecallProjection(false)
	trap := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("control redirect followed") }))
	defer trap.Close()
	for _, tc := range []struct {
		name       string
		patch, get int
		readback   string
	}{
		{"patch refused", 403, 200, good}, {"patch redirected", 307, 200, good}, {"get unavailable", 200, 503, "sensitive-marker"}, {"get redirected", 200, 302, good},
		{"missing bool", 200, 200, strings.Replace(good, `"multi_hop_enabled":false`, "", 1)},
		{"null", 200, 200, strings.Replace(good, `"multi_hop_enabled":false`, `"multi_hop_enabled":null`, 1)},
		{"wrong type", 200, 200, strings.Replace(good, `"multi_hop_enabled":false`, `"multi_hop_enabled":"false"`, 1)},
		{"bad case", 200, 200, strings.Replace(good, `"multi_hop_enabled":false`, `"MULTI_HOP_ENABLED":false`, 1)},
		{"duplicate", 200, 200, strings.Replace(good, `"multi_hop_enabled":false`, `"multi_hop_enabled":true,"multi_hop_enabled":false`, 1)},
		{"invalid marker", 200, 200, strings.Replace(good, `"invalid_stored_value":false`, `"invalid_stored_value":true`, 1)},
		{"missing marker", 200, 200, strings.Replace(good, `"invalid_stored_value":false,`, "", 1)},
		{"missing item", 200, 200, strings.Replace(good, `"items":`, `"other":`, 1)},
		{"not durable", 200, 200, strings.Replace(good, `"value":"false"`, `"value":""`, 1)},
		{"empty revision time", 200, 200, strings.Replace(good, `"update_time":"2026-12-18T06:00:00.123456789Z"`, `"update_time":""`, 1)},
		{"malformed revision time", 200, 200, strings.Replace(good, `2026-12-18T06:00:00.123456789Z`, `invalid`, 1)},
		{"invalid revision time offset", 200, 200, strings.Replace(good, `2026-12-18T06:00:00.123456789Z`, `2026-12-18T06:00:00.123456789+24:00`, 1)},
		{"invalid item time offset", 200, 200, strings.Replace(good, `2026-12-18T06:00:00.123457Z`, `2026-12-18T06:00:00.123457+24:00`, 1)},
		{"null item time", 200, 200, strings.Replace(good, `"updated_at":"2026-12-18T06:00:00.123457Z"`, `"updated_at":null`, 1)},
		{"noncanonical item time", 200, 200, strings.Replace(good, `2026-12-18T06:00:00.123457Z`, `2026-12-18T06:00:00.1234570Z`, 1)},
		{"zero item time", 200, 200, strings.Replace(good, `2026-12-18T06:00:00.123457Z`, `0001-01-01T00:00:00Z`, 1)},
		{"mismatched", 200, 200, syntheticRecallProjection(true)}, {"malformed", 200, 200, "sensitive-marker"},
		{"oversized", 200, 200, good + strings.Repeat(" ", 8192)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan string, 3)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- r.Method
				status, payload := tc.patch, good
				if r.Method == http.MethodGet {
					status, payload = tc.get, tc.readback
				}
				if status/100 == 3 {
					w.Header().Set("Location", trap.URL+"/not-control")
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, payload)
			}))
			defer srv.Close()
			f := hopTarget(t, "multi_turn", srv.URL)
			target, err := f.verify()
			require.NoError(t, err)
			err = prepareHopControl(t.Context(), "run", f.m, target)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "sensitive-marker")
			require.NotContains(t, err.Error(), target.token)
			if tc.patch == 200 {
				require.Len(t, calls, 2)
			} else {
				require.Len(t, calls, 1)
			}
		})
	}
}

func TestHopControlHonorsCallerCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("cancelled setup contacted portal") }))
	defer srv.Close()
	f := hopTarget(t, "single", srv.URL)
	target, err := f.verify()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, prepareHopControl(ctx, "run", f.m, target), context.Canceled)
}

const rerankRevision = "2026-12-18T06:00:00.123456789Z"

func syntheticDecisionProjection() map[string]any {
	sets := map[string]map[string]any{"preferences": {}, "effective": {}, "overrides": {}}
	items := []map[string]any{}
	for _, p := range rerankPreferences {
		for k, v := range sets {
			v[p.field] = k == "overrides" || p.enabled
		}
		v := strconv.FormatBool(p.enabled)
		items = append(items, map[string]any{"key": p.key, "value": v, "effective_value": v, "source": "override", "updated_at": rerankRevision})
	}
	for _, k := range []string{domain.AppConfigDecisionMaxInputTokens, domain.AppConfigDecisionMaxQuestionInputTokens} {
		items = append(items, map[string]any{"key": k, "value": "", "effective_value": "32000", "source": "default", "updated_at": "0001-01-01T00:00:00Z"})
	}
	eff := map[string]any{"provider": map[string]any{"configured": true, "provider": "openai", "model": "gpt-6-luna",
		"max_input_tokens": 32000, "max_question_input_tokens": 32000, "long_context_enabled": false},
		"last_verified_at": rerankRevision, "stale": false, "revision": rerankRevision}
	for k, v := range sets {
		eff[k] = v
	}
	return map[string]any{"items": items, "effective": eff, "update_time": rerankRevision}
}

func TestHopControlRerankReadsBothCommittedSectionsAfterBothWrites(t *testing.T) {
	for _, reader := range []string{"single", "multi_turn"} {
		for _, drift := range []bool{false, true} {
			att := &verifiedRerankAdmission{dir: t.TempDir(), profileSHA: strings.Repeat("b", 64)}
			info, err := os.Lstat(att.dir)
			require.NoError(t, err)
			att.verifiedDir = info
			record := filepath.Join(att.dir, rerankwire.SettingsReceiptName)
			calls := make(chan string, 5)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- r.Method + " " + r.URL.Path
				if _, err := os.Lstat(record); !errors.Is(err, os.ErrNotExist) {
					t.Error("settings published before both complete readbacks")
				}

				if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("A", 43) {
					t.Error("unexpected authorization")
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch r.URL.Path {
				case "/control/api/config/decisions":
					if r.Method == "PATCH" {
						var patch struct{ Items []struct{ Key, Value string } }
						if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || len(patch.Items) != 6 {
							t.Error("invalid Decision preferences patch")
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						for i, p := range rerankPreferences {
							if patch.Items[i].Key != p.key || patch.Items[i].Value != strconv.FormatBool(p.enabled) {
								t.Error("only the intended preferences may change")
								w.WriteHeader(http.StatusBadRequest)
								return
							}
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": syntheticDecisionProjection()})
				case "/control/api/config/recall":
					v := syntheticRecallProjection(reader == "single")
					if r.Method == "PATCH" {
						var patch struct{ Items []struct{ Key, Value string } }
						if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || len(patch.Items) != 1 ||
							patch.Items[0].Key != recallControlKey || patch.Items[0].Value != strconv.FormatBool(reader == "single") {
							t.Error("invalid Recall hop-only patch")
							w.WriteHeader(http.StatusBadRequest)
							return
						}
					}
					if drift && r.Method == "GET" {
						v = strings.Replace(v, rerankRevision, "2026-12-18T06:00:01Z", 1)
					}
					_, _ = io.WriteString(w, v)
				default:
					t.Error("unexpected portal section")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			f := hopTarget(t, reader, srv.URL)
			target, err := f.verify()
			require.NoError(t, err)
			f.m.RecallTrial = rerankwire.Trial
			f.m.RerankBinding = syntheticNativeJob(f.m.SourceRevision)
			target.rerankAdmission = att
			err = prepareHopControl(t.Context(), "run", f.m, target)
			srv.Close()
			if drift {
				require.Error(t, err)
				require.Empty(t, target.settingsRevision)
				_, err := os.Lstat(record)
				require.ErrorIs(t, err, os.ErrNotExist)
			} else {
				require.NoError(t, err)
				require.Equal(t, rerankRevision, target.settingsRevision)
				raw, err := os.ReadFile(record)
				require.NoError(t, err)
				var got rerankwire.SettingsReceipt
				require.NoError(t, json.Unmarshal(raw, &got))
				require.True(t, got.ValidFor(att.profileSHA))
				require.Equal(t, target.settingsRevision, got.SettingsRevision)
				require.ErrorIs(t, att.publish(t.Context(), "2026-12-18T06:00:01Z"), errOwnedRerankAdmission)
				unchanged, err := os.ReadFile(record)
				require.NoError(t, err)
				require.Equal(t, raw, unchanged)
			}
			require.Len(t, calls, 4)
			for _, method := range []string{"PATCH", "GET"} {
				for _, section := range []string{"decisions", "recall"} {
					require.Equal(t, method+" /control/api/config/"+section, <-calls)
				}
			}
		}
	}
}

func TestHopControlRerankRejectsStaleDefaultOrAbsentFalse(t *testing.T) {
	encode := func(data map[string]any) *strings.Reader {
		raw, err := json.Marshal(map[string]any{"data": data})
		require.NoError(t, err)
		return strings.NewReader(string(raw))
	}
	require.True(t, verifyDecisionProjection(encode(syntheticDecisionProjection())))
	for _, change := range []func(map[string]any){
		func(d map[string]any) { d["effective"].(map[string]any)["stale"] = true },
		func(d map[string]any) {
			delete(d["effective"].(map[string]any)["preferences"].(map[string]any), "security_review")
		},
		func(d map[string]any) {
			d["effective"].(map[string]any)["provider"].(map[string]any)["model"] = "other"
		},
		func(d map[string]any) { d["items"].([]map[string]any)[0]["source"] = "default" },
		func(d map[string]any) { d["items"].([]map[string]any)[5]["value"] = nil },
		func(d map[string]any) {
			d["effective"].(map[string]any)["overrides"].(map[string]any)["deduplication"] = false
		},
		func(d map[string]any) {
			d["effective"].(map[string]any)["effective"].(map[string]any)["topic_assignment"] = true
		},
	} {
		data := syntheticDecisionProjection()
		change(data)
		require.False(t, verifyDecisionProjection(encode(data)))
	}
}
