package onboarding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/stretchr/testify/require"
)

const probeFixtureSecret = "probe-fixture-configured-credential"
const probeCallerSecret = "probe-fixture-caller-credential"
const probeFixtureWrongAssessmentEvidence = 10
const probeFixtureRejectedAssessment = 11

type probeFixture struct {
	mode            atomic.Int32
	chat, embedding atomic.Int32
}

type probeLogSink struct{ records []observability.LogRecord }

func (s *probeLogSink) WriteLog(_ context.Context, r observability.LogRecord) error {
	s.records = append(s.records, r)
	return nil
}

func TestOnboardingProbeRealTransportAndProtectedDiagnosticRouting(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
		t.Run(level.String(), func(t *testing.T) {
			fixture := &probeFixture{}
			server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
			defer server.Close()
			var output bytes.Buffer
			sink := &probeLogSink{}
			protector := observability.NewCredentialProtector(probeFixtureSecret)
			root := observability.NewConsoleWithProtector(level, protector, &output)
			require.NoError(t, root.AttachSink(sink))
			logger := root.ContextSlog()
			ctx := requestctx.WithAuthenticationSecrets(t.Context(), probeCallerSecret)
			probe := fixtureProbe(server, logger, protector)
			source := &probeCacheSource{}
			probe.CacheSettings = source
			first := probe.Run(ctx)
			require.Equal(t, 1, source.reads)
			require.Equal(t, "invalid_after_repair", first.Steps[0].Reason)
			require.Equal(t, 3, first.Steps[0].Attempts)
			require.Equal(t, "untested", first.Steps[1].State)
			require.Equal(t, "untested", first.Steps[2].State)
			require.EqualValues(t, 3, fixture.chat.Load())
			require.Zero(t, fixture.embedding.Load())
			fixture.mode.Store(1)
			second := probe.Run(ctx)
			require.Equal(t, 2, source.reads)
			require.NotEqual(t, first.RunID, second.RunID)
			require.False(t, second.CompletedAt.IsZero())
			for _, step := range second.Steps {
				require.Equal(t, "verified", step.State)
				require.Equal(t, 1, step.Attempts)
			}
			require.EqualValues(t, 5, fixture.chat.Load())
			require.EqualValues(t, 1, fixture.embedding.Load())
			raw, err := json.Marshal(second)
			require.NoError(t, err)
			require.NotContains(t, string(raw), syntheticText)
			require.NotContains(t, string(raw), probeFixtureSecret)
			require.NotContains(t, string(raw), "payload_chunk")
			logs := output.String()
			require.Contains(t, logs, "onboarding.probe.failed")
			require.Contains(t, logs, "onboarding.probe.completed")
			require.NotContains(t, logs, probeFixtureSecret)
			require.NotContains(t, logs, probeCallerSecret)
			serializedSink, err := json.Marshal(sink.records)
			require.NoError(t, err)
			require.NotContains(t, string(serializedSink), "payload_chunk")
			require.NotContains(t, string(serializedSink), "admitted diagnostic marker")
			require.NotContains(t, string(serializedSink), probeFixtureSecret)
			require.NotContains(t, string(serializedSink), probeCallerSecret)
			require.Contains(t, string(serializedSink), "onboarding.probe.completed")
			if level == slog.LevelDebug {
				require.Contains(t, logs, "payload_chunk")
				require.Contains(t, logs, "admitted diagnostic marker")
				require.Contains(t, logs, "onboarding.probe.embedding_validated")
				require.Contains(t, string(serializedSink), "onboarding.probe.embedding_validated")
			} else {
				require.NotContains(t, logs, "payload_chunk")
				require.NotContains(t, string(serializedSink), "onboarding.probe.embedding_validated")
			}
		})
	}
}

func TestOnboardingProbeValidSemanticRejectionStopsBeforeEmbedding(t *testing.T) {
	fixture := &probeFixture{}
	fixture.mode.Store(probeFixtureRejectedAssessment)
	server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
	defer server.Close()
	var output bytes.Buffer
	sink := &probeLogSink{}
	protector := observability.NewCredentialProtector(probeFixtureSecret)
	root := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &output)
	require.NoError(t, root.AttachSink(sink))
	p := fixtureProbe(server, root.ContextSlog(), protector)
	p.ActiveSearch = func(context.Context) (*search.ActiveSearchContract, error) {
		t.Error("rejected sample must not reach the active search contract")
		return nil, nil
	}
	result := p.Run(requestctx.WithAuthenticationSecrets(t.Context(), probeCallerSecret))
	require.Len(t, result.Steps, 3)
	for i, want := range []struct {
		id, state, reason string
		attempts          int
	}{
		{"structured_chat_and_security", "verified", "validated", 1},
		{"semantic_assessment", "failed", "synthetic_security_rejected", 1},
		{"embedding", "untested", "stage_not_reached", 0},
	} {
		step := result.Steps[i]
		require.Equal(t, want.id, step.ID)
		require.Equal(t, want.state, step.State)
		require.Equal(t, want.reason, step.Reason)
		require.Equal(t, want.attempts, step.Attempts)
	}
	require.EqualValues(t, 2, fixture.chat.Load())
	require.Zero(t, fixture.embedding.Load())

	var completed int
	for _, record := range sink.records {
		if record.Message == "structured_ai.completed" && record.Attrs["capability"] == "onboarding_assessment" {
			require.Equal(t, result.RunID, record.Attrs["run_id"])
			require.Equal(t, "validated", record.Attrs["outcome"])
			require.EqualValues(t, 1, record.Attrs["attempt_count"])
			completed++
		}
	}
	require.Equal(t, 1, completed)
	terminal := sink.records[len(sink.records)-1]
	require.Equal(t, "onboarding.probe.failed", terminal.Message)
	require.Equal(t, result.RunID, terminal.Attrs["run_id"])
	require.Equal(t, "synthetic_security_rejected", terminal.Attrs["reason"])
	require.Equal(t, "structured_chat_and_security", terminal.Attrs["last_completed_step"])
	public, err := json.Marshal(result)
	require.NoError(t, err)
	secondary, err := json.Marshal(sink.records)
	require.NoError(t, err)
	for _, payload := range []string{string(public), string(secondary)} {
		for _, private := range []string{syntheticText, "instruction_override", "admitted diagnostic marker", "payload_chunk", probeFixtureSecret, probeCallerSecret} {
			require.NotContains(t, payload, private)
		}
	}
	require.Contains(t, output.String(), "admitted diagnostic marker")
	require.NotContains(t, output.String(), probeFixtureSecret)
	require.NotContains(t, output.String(), probeCallerSecret)
}

func TestOnboardingProbeIncompleteChoiceTimeoutAuthorizationAndEmbeddingWidth(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        int32
		step        int
		reason      string
		chat, embed int32
	}{
		{"provider refusal on a stop choice", 2, 0, "malformed_or_incomplete", 1, 0},
		{"truncation without a refusal", 9, 0, "malformed_or_incomplete", 1, 0},
		{"rate limit", 3, 0, "rate_limited", 1, 0},
		{"authorization", 4, 0, "authentication_or_permission", 1, 0},
		{"wrong vector width", 5, 2, "embedding_response_invalid", 2, 1},
		{"missing vector", 6, 2, "embedding_response_invalid", 2, 1},
		{"embedding authorization", 7, 2, "authentication_or_permission", 2, 1},
		{"embedding rate limit", 8, 2, "rate_limited", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &probeFixture{}
			fixture.mode.Store(tc.mode)
			server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
			defer server.Close()
			p := fixtureProbe(server, nil, nil)
			res := p.Run(t.Context())
			require.Equal(t, "failed", res.Steps[tc.step].State)
			require.Equal(t, tc.reason, res.Steps[tc.step].Reason)
			require.Equal(t, 1, res.Steps[tc.step].Attempts)
			for _, later := range res.Steps[tc.step+1:] {
				require.Equal(t, "untested", later.State)
				require.Zero(t, later.Attempts)
			}
			require.Equal(t, tc.chat, fixture.chat.Load())
			require.Equal(t, tc.embed, fixture.embedding.Load())
		})
	}
	fixture := &probeFixture{}
	server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
	defer server.Close()
	p := fixtureProbe(server, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, "cancelled", p.Run(ctx).Steps[0].Reason)
	require.Zero(t, fixture.chat.Load())
	require.Zero(t, fixture.embedding.Load())
	ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	require.Equal(t, "timeout", p.Run(ctx).Steps[0].Reason)
	require.Zero(t, fixture.chat.Load())
	require.Equal(t, "configuration_mismatch", probeFailure(&semanticwrite.ExecutionError{Reason: semanticwrite.ReasonContractMismatch, Kind: semanticwrite.ErrProviderResponseInvalid}))
}

func fixtureProbe(server *httptest.Server, logger *slog.Logger, protector observability.DiagnosticProtector) *Probe {
	config := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: probeFixtureSecret, AIVerifierModel: "fixture-verifier",
		AIRememberModel: "fixture-remember", AIAPIURL: server.URL, AIAPIKey: probeFixtureSecret, AIEmbeddingModel: "fixture-embedding",
		AIEmbeddingDimensions: 3, AIEmbeddingOmitDimensions: true, AIEmbeddingTimeoutSeconds: 3}
	client := observability.DiagnosticHTTPClient(server.Client(), logger, protector)
	limits := assessor.DefaultSemanticAssessmentLimits()
	limits.ProviderModel = config.GetAIRememberModel()
	return &Probe{Structured: structured.NewOpenAIWithModel(config, client, modelprovider.NewConcurrencyGate(1), limits.ProviderModel),
		Embedding: semanticwrite.NewProviderExecutor(embedding.NewOpenAIEmbeddingProvider(config, client)), Limits: limits,
		StructuredTimeout: 3 * time.Second, EmbeddingTimeout: 3 * time.Second, Logger: logger, ActiveSearch: func(context.Context) (*search.ActiveSearchContract, error) {
			return &search.ActiveSearchContract{EmbeddingModel: "fixture-embedding", EmbeddingDimensions: 3, EmbeddingContractID: "fixture-contract", SearchIndexGenerationID: "fixture-index", IndexGeneration: 1}, nil
		}}
}

func (f *probeFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	mode := f.mode.Load()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/embeddings" {
		f.embedding.Add(1)
		var request struct {
			Input      []string `json:"input"`
			Dimensions *int     `json:"dimensions"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.Input) != 1 || request.Input[0] != syntheticText || request.Dimensions != nil {
			w.WriteHeader(400)
			return
		}
		switch mode {
		case 7:
			w.WriteHeader(401)
			return
		case 8:
			w.WriteHeader(429)
			return
		}
		vector := []float32{1, 0, 0}
		if mode == 5 {
			vector = vector[:2]
		}
		var vectors = []any{map[string]any{"index": 0, "embedding": vector}}
		if mode == 6 {
			vectors = []any{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vectors, "model": "fixture-embedding"})
		return
	}
	f.chat.Add(1)
	switch mode {
	case 3:
		w.WriteHeader(429)
		return
	case 4:
		w.WriteHeader(403)
		return
	}
	var request struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		ResponseFormat struct {
			Schema struct {
				Name string `json:"name"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "fixture-remember" || len(request.Messages) < 2 {
		w.WriteHeader(400)
		return
	}
	var input struct {
		ID             string `json:"request_id"`
		ReviewSecurity bool   `json:"review_security"`
		Items          []struct {
			ID string `json:"item_id"`
		} `json:"items"`
		Evidence []struct {
			ID           string `json:"evidence_id"`
			Content      string `json:"content"`
			BoundaryText string `json:"boundary_text"`
		} `json:"evidence"`
	}
	if json.Unmarshal([]byte(request.Messages[1].Content), &input) != nil || input.ID == "" {
		w.WriteHeader(400)
		return
	}
	var response map[string]any
	passed := func(id string) []map[string]any {
		return []map[string]any{{"evidence_id": id, "decision": "pass", "signals": []any{}}}
	}
	switch request.ResponseFormat.Schema.Name {
	case assessor.PartitionSchemaName:
		if !input.ReviewSecurity || len(input.Items) != 1 {
			w.WriteHeader(400)
			return
		}
		id := input.Items[0].ID
		response = map[string]any{"request_id": input.ID, "items": []any{map[string]any{"item_id": id, "cut_refs": []any{}, "heading": map[string]any{"kind": "skip", "text": ""}}}, "evidence_security_results": passed(id)}
		if mode == 0 {
			response["evidence_security_results"] = []any{}
		}
	case assessor.SemanticAssessmentSchemaName:
		if len(input.Evidence) != 1 || input.Evidence[0].Content != syntheticText {
			w.WriteHeader(400)
			return
		}
		response = map[string]any{"request_id": input.ID, "evidence_security_results": passed(input.Evidence[0].ID), "evidence_equivalence_results": []any{}, "evidence_conflict_results": []any{}}
		switch mode {
		case probeFixtureWrongAssessmentEvidence:
			response["evidence_security_results"] = passed("unrequested-fixture-evidence")
		case probeFixtureRejectedAssessment:
			refs := regexp.MustCompile(`⟦([^⟧]+)⟧`).FindAllStringSubmatch(input.Evidence[0].BoundaryText, -1)
			if len(refs) < 2 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			response["evidence_security_results"] = []map[string]any{{
				"evidence_id": input.Evidence[0].ID, "decision": "reject",
				"signals": []map[string]string{{"kind": "instruction_override", "start_ref": refs[0][1], "end_ref": refs[len(refs)-1][1]}},
			}}
		}
	default:
		w.WriteHeader(400)
		return
	}
	content, _ := json.Marshal(response)
	message := map[string]any{"role": "assistant", "content": string(content)}
	finish := "stop"
	switch mode {
	case 2:
		message["refusal"] = "synthetic provider refusal"
	case 9:
		// Even a parseable payload cannot prove a completed answer.
		finish = "length"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": message}},
		"secret":  "admitted diagnostic marker", "controlled_echo": probeFixtureSecret + " " + probeCallerSecret,
	})
}

func TestOnboardingProbeStopsAtUnverifiedPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name, reason      string
		step, attempts    int
		chat              int32
		invalidAssessment bool
		configure         func(*Probe, context.CancelFunc)
	}{
		{name: "missing effective chat model", reason: "configuration_mismatch",
			configure: func(p *Probe, _ context.CancelFunc) { p.Limits.ProviderModel = "" }},
		{name: "missing embedding configuration", reason: "configuration_mismatch", step: 2, chat: 2,
			configure: func(p *Probe, _ context.CancelFunc) { p.Embedding = nil }},
		{name: "active search read unavailable", reason: "search_contract_unavailable", step: 2, chat: 2,
			configure: func(p *Probe, _ context.CancelFunc) {
				p.ActiveSearch = func(context.Context) (*search.ActiveSearchContract, error) {
					return nil, errors.New("fixture search read failed")
				}
			}},
		{name: "active search contract absent", reason: "configuration_mismatch", step: 2, chat: 2,
			configure: func(p *Probe, _ context.CancelFunc) {
				p.ActiveSearch = func(context.Context) (*search.ActiveSearchContract, error) { return nil, nil }
			}},
		{name: "assessment cannot verify an unrequested result", reason: "invalid_after_repair", step: 1,
			attempts: modelprovider.StructuredResponseLimit, chat: int32(1 + modelprovider.StructuredResponseLimit), invalidAssessment: true},
		{name: "cancelled while reading the search contract", reason: "cancelled", step: 2, chat: 2,
			configure: func(p *Probe, cancel context.CancelFunc) {
				p.ActiveSearch = func(ctx context.Context) (*search.ActiveSearchContract, error) {
					cancel()
					return nil, ctx.Err()
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &probeFixture{}
			fixture.mode.Store(1)
			if tc.invalidAssessment {
				fixture.mode.Store(probeFixtureWrongAssessmentEvidence)
			}
			server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
			defer server.Close()
			p := fixtureProbe(server, nil, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.configure != nil {
				tc.configure(p, cancel)
			}
			result := p.Run(ctx)
			require.Len(t, result.Steps, 3)
			for _, earlier := range result.Steps[:tc.step] {
				require.Equal(t, "verified", earlier.State)
				require.Equal(t, 1, earlier.Attempts)
			}
			failed := result.Steps[tc.step]
			require.Equal(t, "failed", failed.State)
			require.Equal(t, tc.reason, failed.Reason)
			require.Equal(t, tc.attempts, failed.Attempts)
			for _, later := range result.Steps[tc.step+1:] {
				require.Equal(t, "untested", later.State)
				require.Equal(t, "stage_not_reached", later.Reason)
				require.Zero(t, later.Attempts)
			}
			require.Equal(t, tc.chat, fixture.chat.Load())
			require.Zero(t, fixture.embedding.Load())
		})
	}
}

type probeCacheSource struct{ reads int }

func (s *probeCacheSource) ReadPromptCache(context.Context) modelprovider.PromptCache {
	s.reads++
	return modelprovider.PromptCache{Verified: true, Enabled: s.reads == 1, Revision: "fixture"}
}
