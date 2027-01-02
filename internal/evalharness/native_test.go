package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestRunnerGuardRejectsLocalExecutionAndReruns(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "")
	require.ErrorContains(t, RequireRunner(), "local execution")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	t.Setenv("GITHUB_RUN_ID", "42")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	require.NoError(t, RequireRunner())
	t.Setenv("GITHUB_RUN_ATTEMPT", "2")
	require.ErrorContains(t, RequireRunner(), "reruns")
}

func TestNativeReadinessRejectsActiveGroupingAndSearchDrift(t *testing.T) {
	manifest := Manifest{Model: "synthetic", ContextWindowTokens: 500000, EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536}
	observation := NativeObservation{GroupingPaused: true}
	require.NoError(t, json.Unmarshal([]byte(`{"search":{"status":"converged","expected_documents":1,"current_documents":1,"contract":{"model":"text-embedding-3-small","dimensions":1536}}}`), &observation))
	require.NoError(t, NativeReady(observation, manifest))
	for name, change := range map[string]func(*NativeObservation){
		"foreign source":       func(o *NativeObservation) { o.ForeignSources = 1 },
		"search drift":         func(o *NativeObservation) { o.Search.Drifted = 1 },
		"embedding identity":   func(o *NativeObservation) { o.Search.Contract.Model = "different" },
		"embedding dimensions": func(o *NativeObservation) { o.Search.Contract.Dimensions = 1024 },
		"enabled":              func(o *NativeObservation) { o.GroupingEnabled = true },
		"unpaused":             func(o *NativeObservation) { o.GroupingPaused = false },
		"busy":                 func(o *NativeObservation) { o.GroupingBusy = true },
	} {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(observation)
			require.NoError(t, err)
			var changed NativeObservation
			require.NoError(t, json.Unmarshal(body, &changed))
			change(&changed)
			require.Error(t, NativeReady(changed, manifest))
		})
	}
}

func TestRunnerStartupFailureStillDrainsAndCapturesCompleteDenominators(t *testing.T) {
	const key = "startup-key-canary-7413"
	var logs bytes.Buffer
	capture := captureFixture(&logs)
	capture.Protector = NewRunnerCredentialProtector(key)
	client := &HTTPClient{Capture: capture, Client: http.DefaultClient}
	collected := false
	native := &Native{Scope: Scope{TeamID: "invalid"}, Client: client, ControlToken: key,
		ServerUsage: map[string]UsageTotals{"heading_assessment": {Attempts: 1}},
		RuntimeLogs: func(ctx context.Context) error {
			require.NoError(t, ctx.Err(), "shutdown retains its own bound after work cancellation")
			collected = true
			return errors.New("capture unavailable " + key)
		}}
	manifest := Manifest{RunID: capture.RunID, Condition: "off", ImportWorkers: 20, OutputDir: t.TempDir(), ModelDeadline: time.Now().Add(time.Minute), HeadingPolicy: "remember.heading.v1"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report, err := Run(ctx, manifest, []CorpusItem{{SourceDocID: "source", Content: "Public text."}}, []Question{{ID: "question", Query: "Public question?"}}, client, nil, native)
	require.ErrorContains(t, err, "invalid runner team identity")
	require.ErrorContains(t, err, "scoring performed historical heading work")
	require.True(t, collected)
	require.False(t, report.Complete)
	require.False(t, report.CaptureComplete)
	require.Equal(t, 2, report.ExpectedAnswers)
	require.Zero(t, report.CompletedAnswers)
	require.Equal(t, "seed verification incomplete", report.Failure)
	body, err := os.ReadFile(filepath.Join(manifest.OutputDir, "scores.json"))
	require.NoError(t, err)
	require.NotContains(t, string(body), key)
	events := capturedEvents(t, logs.Bytes())
	require.Equal(t, "started", events[0].Kind)
	require.Equal(t, "finished", events[len(events)-1].Kind)
	for _, event := range events {
		require.NotContains(t, string(event.Payload), key)
	}
}

func TestRunnerRejectsCapturedDecisionTrafficWhenDisabled(t *testing.T) {
	for _, workload := range []string{"recall_reranking", "recall_evidence_assessment"} {
		t.Run(workload, func(t *testing.T) {
			client := &HTTPClient{Capture: captureFixture(&bytes.Buffer{})}
			native := &Native{Client: client}
			native.RuntimeLogs = func(context.Context) error {
				native.ServerUsage = map[string]UsageTotals{workload: {Attempts: 1}}
				return nil
			}
			// Even an incomplete run must check the captured calls at shutdown.
			m := Manifest{RunID: client.Capture.RunID, Condition: "off", DecisionProvider: "absent", OutputDir: t.TempDir(), ModelDeadline: time.Now()}
			report, err := Run(t.Context(), m, nil, []Question{{ID: "q"}}, client, nil, native)
			require.ErrorContains(t, err, "unexpected Decision API traffic")
			require.False(t, report.Complete)
		})
	}
}

func TestRunnerRejectsInvalidSetupBeforeScoring(t *testing.T) {
	capture := captureFixture(&bytes.Buffer{})
	client := &HTTPClient{Capture: capture, Client: http.DefaultClient}
	native := &Native{Client: client}
	manifest := Manifest{Condition: "off", AnswerWorkers: 3}
	_, err := Run(t.Context(), manifest, nil, nil, nil, nil, native)
	require.ErrorContains(t, err, "runner dependencies are required")
	_, err = Run(t.Context(), manifest, nil, nil, client, nil, native)
	require.ErrorContains(t, err, "answer_workers must be 4..10")
	manifest.AnswerWorkers = 4
	manifest.OutputDir = filepath.Join(t.TempDir(), "output")
	require.NoError(t, os.WriteFile(manifest.OutputDir, nil, 0600))
	_, err = Run(t.Context(), manifest, nil, nil, client, nil, native)
	var unavailable *os.PathError
	require.ErrorAs(t, err, &unavailable)
	require.Equal(t, manifest.OutputDir, unavailable.Path)
	manifest.OutputDir = t.TempDir()
	client.Capture = &Capture{}
	_, err = Run(t.Context(), manifest, nil, nil, client, nil, native)
	require.ErrorContains(t, err, "DEBUG benchmark console capture is required")
}

func TestRunnerEarlyCancellationStopsBeforeCapture(t *testing.T) {
	for _, cutoff := range []bool{false, true} {
		var logs bytes.Buffer
		capture := captureFixture(&logs)
		var controlCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			controlCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(server.Close)
		client := &HTTPClient{Capture: capture, Client: server.Client()}
		var steps []string
		native := &Native{Scope: Scope{TeamID: "invalid"}, Client: client, ControlURL: server.URL, ControlToken: "fixture",
			StopRuntime: func(ctx context.Context, waitOnly bool) error {
				require.NoError(t, ctx.Err())
				require.Equal(t, cutoff, waitOnly)
				steps = append(steps, "stop")
				return nil
			},
			RuntimeLogs: func(ctx context.Context) error {
				require.NoError(t, ctx.Err())
				steps = append(steps, "capture")
				return nil
			}}
		deadline := time.Now().Add(time.Minute)
		if cutoff {
			deadline = time.Now().Add(-time.Minute)
		}
		manifest := Manifest{RunID: capture.RunID, Condition: "off", OutputDir: t.TempDir(), ModelDeadline: deadline}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		report, err := Run(ctx, manifest, nil, nil, client, nil, native)
		require.Error(t, err)
		require.False(t, report.Complete)
		require.Zero(t, controlCalls.Load())
		require.Equal(t, []string{"stop", "capture"}, steps)
	}
}

func TestServerSettingsReadOnly(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Error("unexpected settings write")
			}
			switch r.URL.Path {
			case "/control/api/config/decisions":
				json.NewEncoder(w).Encode(map[string]any{"data": domain.DecisionConfigSettings{Effective: domain.DecisionRuntimeConfig{Stale: invalid, Provider: domain.DecisionProviderStatus{Configured: true, Model: "private-canary"}}}})
			case "/control/api/config/recall":
				json.NewEncoder(w).Encode(map[string]any{"data": domain.RecallConfigSettings{InvalidStoredValue: invalid, Effective: domain.RecallRuntimeConfig{MultiHopEnabled: true}}})
			default:
				http.NotFound(w, r)
			}
		}))
		n := Native{Client: &HTTPClient{Client: server.Client()}, ControlURL: server.URL}
		s := n.serverSettings(t.Context())
		server.Close()
		data, err := json.Marshal(s)
		require.NoError(t, err)
		if invalid {
			require.Equal(t, &ServerSettings{}, s)
			require.Error(t, s.validateLive(true))
			continue
		}
		require.JSONEq(t, `{"decision_configured":true,"recall_reranking":false,"multi_hop":true,"expansion":null}`, string(data))
		require.NoError(t, s.validateLive(true), "an explicit reranking opt-out is valid")
	}
}

func TestLiveSettingsRequireConfiguredDecisionsAndMultiHop(t *testing.T) {
	on, off := true, false
	settings := ServerSettings{DecisionConfigured: &on, RecallReranking: &on, MultiHop: &on}
	require.NoError(t, settings.validateLive(true))
	require.Error(t, settings.validateLive(false))
	noHop := settings
	noHop.MultiHop = &off
	require.NoError(t, noHop.validateLive(false))
	noHop.DecisionConfigured = &off
	require.Error(t, noHop.validateLive(false))
	for _, disabled := range []*bool{nil, &off} {
		s := settings
		s.DecisionConfigured = disabled
		require.Error(t, s.validateLive(true))
		s = settings
		s.MultiHop = disabled
		require.Error(t, s.validateLive(true))
	}
	settings.RecallReranking = nil
	require.Error(t, settings.validateLive(true))
}
