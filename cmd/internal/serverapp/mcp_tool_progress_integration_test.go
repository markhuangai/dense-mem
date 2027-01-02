//go:build integration

package serverapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/http/handler"
	"github.com/markhuangai/dense-mem/internal/http/middleware"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallpostgres "github.com/markhuangai/dense-mem/internal/recall/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	session "github.com/markhuangai/dense-mem/internal/session/contract"
	sessionpostgres "github.com/markhuangai/dense-mem/internal/session/postgres"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type toolProgressConfig struct{}

func (toolProgressConfig) EquivalenceMaintenanceRuntimeConfig(context.Context) (domain.EquivalenceMaintenanceConfig, error) {
	return domain.EquivalenceMaintenanceConfig{Enabled: true}, nil
}

type toolProgressTransport struct {
	gate modelprovider.ConcurrencyGate
}

func (p *toolProgressTransport) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	if request.SchemaName != session.ExtractionVersion {
		return partitionFixtureComplete(request)
	}
	if p.gate != nil {
		if err := modelprovider.AcquireConcurrency(ctx, p.gate); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		defer modelprovider.ReleaseConcurrency(p.gate)
	}
	var input session.ExtractionRequest
	if err := json.Unmarshal([]byte(request.Messages[1].Content), &input); err != nil {
		return modelprovider.StructuredResult{}, err
	}
	if len(request.Messages) == 2 && strings.Contains(request.Messages[1].Content, "[tool:regenerate]") {
		return modelprovider.StructuredResult{Content: "invalid complete extraction"}, nil
	}
	result := session.ExtractionResponse{RequestID: input.RequestID, Coverage: []string{}, Excerpts: []session.Excerpt{}, SecuritySignals: []session.ExtractionSignal{}}
	for _, segment := range input.Window.Core {
		result.Coverage = append(result.Coverage, segment.Ref)
		result.Excerpts = append(result.Excerpts, session.Excerpt{EventIndex: segment.EventIndex, Start: segment.Start, End: segment.End, Content: segment.Text})
	}
	body, err := json.Marshal(result)
	return modelprovider.StructuredResult{Content: string(body)}, err
}

type toolProgressEmbedder struct{ progressPostgresEmbedder }

func (p *toolProgressEmbedder) Embed(ctx context.Context, text string) ([]float32, string, error) {
	vectors, model, err := p.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, model, err
	}
	return vectors[0], model, nil
}

type toolProgressLog struct {
	mu   sync.Mutex
	body bytes.Buffer
}

func (l *toolProgressLog) Write(value []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.body.Write(value)
}
func (l *toolProgressLog) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.body.String() }

type mcpToolProgressFrame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Token    json.RawMessage `json:"progressToken"`
		Sequence int             `json:"progress"`
		Message  string          `json:"message"`
		Total    *int            `json:"total"`
	} `json:"params"`
	Result struct {
		IsError bool           `json:"isError"`
		Content map[string]any `json:"structuredContent"`
	} `json:"result"`
	Error json.RawMessage `json:"error"`
}

func readMCPToolProgress(body io.Reader, observe func(mcpToolProgressFrame)) ([]mcpToolProgressFrame, error) {
	var frames []mcpToolProgressFrame
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	var data strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" && data.Len() > 0 {
			var frame mcpToolProgressFrame
			if err := json.Unmarshal([]byte(data.String()), &frame); err != nil {
				return frames, err
			}
			frames = append(frames, frame)
			if observe != nil {
				observe(frame)
			}
			data.Reset()
		} else if strings.HasPrefix(line, "data:") {
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if scanner.Err() != nil {
		return frames, scanner.Err()
	}
	if data.Len() > 0 {
		return frames, fmt.Errorf("incomplete MCP progress event")
	}
	return frames, nil
}

func TestMCPToolProgressPostgres(t *testing.T)   { runToolProgressFixture(t, false) }
func TestRecallRetirementIsolation(t *testing.T) { runToolProgressFixture(t, true) }

func runToolProgressFixture(t *testing.T, isolation bool) {
	admin, app, rls, cleanup := setupRememberProcessorIntegrationDB(t)
	t.Cleanup(cleanup)
	model, dimensions := ensureRememberProcessorIntegrationSearchContract(t, admin, rls)
	provider := &progressPostgresAssessor{}
	embedder := &toolProgressEmbedder{progressPostgresEmbedder: progressPostgresEmbedder{rememberProcessorIntegrationSearchEmbedder: rememberProcessorIntegrationSearchEmbedder{model: model, dimensions: dimensions}}}
	transport := &toolProgressTransport{}
	knowledge := knowledgepostgres.NewStore(app, rls)
	traceStore := buildTraceStore(app, rls)
	var logs toolProgressLog
	logger := observability.NewWithHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	bundle := buildApplicationBundle(applicationCompositionDependencies{
		Knowledge: knowledge, RememberPersistence: knowledge, TraceStore: traceStore,
		SessionRepository: sessionpostgres.New(app, rls, knowledge.CommitEvidenceTx, knowledge.WithSubmissionLock),
		RecallSearch:      recallpostgres.NewStore(app, rls, searchpostgres.NewStore(app, rls), recallpostgres.LoadRecallEvidenceConflictRecords),
		Assessor:          provider, SessionAssessor: provider,
		GeneratorTransport: transport, SessionEnabled: true, RememberModel: "tool-progress-extraction", AssessmentLimits: assessor.DefaultSemanticAssessmentLimits(),
		EmbeddingProvider: embedder, RetryEmbeddingProvider: embedding.NewRetryEmbeddingProvider(embedder, logger),
		Metrics: observability.NoopDiscoverabilityMetrics(), Logger: logger,
	})
	// The production composition accepts the full settings port; these fixed settings exercise enabled policy without changing durable configuration.
	bundle.Recall = buildRecallApplication(recallApplicationDependencies{
		Search:   recallpostgres.NewStore(app, rls, searchpostgres.NewStore(app, rls), recallpostgres.LoadRecallEvidenceConflictRecords),
		Provider: embedding.NewRetryEmbeddingProvider(embedder, logger), EquivalenceMaintenanceConfig: toolProgressConfig{}, Logger: logger,
	})
	reg, err := registry.BuildActive(registry.Dependencies{
		RememberBindings: registry.RememberBindings{Service: bundle.Remember}, SessionBindings: registry.SessionBindings{Service: bundle.Session},
		RecallBindings: registry.RecallBindings{Service: bundle.Recall}, TraceBindings: registry.TraceBindings{Service: bundle.Context},
		LifecycleBindings: registry.LifecycleBindings{Service: bundle.Lifecycle},
	})
	require.NoError(t, err)
	actors := map[string]requestctx.Actor{}
	newActor := func(team uuid.UUID) string {
		if team == uuid.Nil {
			team = uuid.New()
			require.NoError(t, accesspostgres.NewTeamRepository(admin, rls).Create(t.Context(), &domain.Team{ID: team, Name: "tool-progress-" + team.String()}))
		}
		id := uuid.New()
		require.NoError(t, accesspostgres.NewCredentialRepository(admin, rls, nil).CreateCredential(t.Context(), &domain.Credential{
			ID: id, TeamID: team, Name: "tool progress " + id.String(), Role: "member", KeyHash: id.String(), KeyPrefix: strings.ReplaceAll(id.String(), "-", "")[:24], KeySuffix: "test", Scopes: []string{"read", "write"},
		}))
		actor, ok := requestctx.ActorFromContext(rememberProcessorActorContext(t, t.Context(), admin, rls, team, id))
		require.True(t, ok)
		actors[id.String()] = actor
		return id.String()
	}
	a := newActor(uuid.Nil)
	b, c := newActor(actors[a].TeamID), newActor(uuid.Nil)
	e := echo.New()
	h := handler.NewMCPHandlerWithLifecycle(reg, logger.ContextSlog(), nil)
	h.SetOperationObserver(observability.NewMCPObserver(registry.ContractToolNames(), nil, nil))
	e.POST("/mcp", h.HandlePost)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := actors[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ctx := correlation.WithID(requestctx.WithActor(r.Context(), actor), r.Header.Get("X-Correlation-ID"))
		ctx = middleware.SetPrincipalForTest(ctx, &middleware.Principal{TeamID: actor.TeamID, OwnerID: actor.OwnerID, Grants: actor.Grants, AllowedSpaces: actor.AllowedSpaces})
		ctx = middleware.SetResolvedTeamIDForTest(ctx, actor.TeamID)
		e.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(server.Close)
	request := func(ctx context.Context, actor, name string, args any, token, accept string) *http.Request {
		meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
		if token != "" {
			meta["progressToken"] = json.RawMessage(token)
		}
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": uuid.NewString(), "method": "tools/call", "params": map[string]any{"name": name, "arguments": args, "_meta": meta}})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/mcp", bytes.NewReader(body))
		require.NoError(t, err)
		for key, value := range map[string]string{"Authorization": "Bearer " + actor, "Content-Type": "application/json", "Accept": accept,
			"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": name, "X-Correlation-ID": uuid.NewString()} {
			req.Header.Set(key, value)
		}
		return req
	}
	call := func(actor, name string, args any, token, accept string, observe func(mcpToolProgressFrame)) []mcpToolProgressFrame {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		req := request(ctx, actor, name, args, token, accept)
		response, err := server.Client().Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var frames []mcpToolProgressFrame
		if strings.Contains(response.Header.Get("Content-Type"), "text/event-stream") {
			frames, err = readMCPToolProgress(response.Body, observe)
		} else {
			var frame mcpToolProgressFrame
			err = json.NewDecoder(response.Body).Decode(&frame)
			frames = append(frames, frame)
		}
		require.NoError(t, err)
		require.NotEmpty(t, frames)
		var matched int
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var record struct {
				Message     string `json:"msg"`
				Tool        string `json:"tool"`
				Correlation string `json:"correlation_id"`
				Team        string `json:"team_id"`
				Profile     string `json:"profile_id"`
				Intervals   []struct {
					Stage    string `json:"stage"`
					Duration int64  `json:"duration_us"`
				} `json:"intervals"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &record))
			if record.Message != "mcp_tool_timing" || record.Correlation != req.Header.Get("X-Correlation-ID") {
				continue
			}
			matched++
			require.Equal(t, name, record.Tool)
			require.Equal(t, actors[actor].TeamID.String(), record.Team)
			require.Equal(t, actors[actor].OwnerID.String(), record.Profile)
			require.NotEmpty(t, record.Intervals)
			if name == "recall_memory" && embedder.gate != nil {
				var wait, retry bool
				for _, interval := range record.Intervals {
					wait = wait || interval.Stage == "query_embedding" && interval.Duration > 0
					retry = retry || interval.Stage == "backoff" && interval.Duration > 0
				}
				require.True(t, wait && retry)
			}
		}
		require.Equal(t, 1, matched)
		for index, frame := range frames[:len(frames)-1] {
			require.Equal(t, "notifications/progress", frame.Method)
			require.Equal(t, token, string(frame.Params.Token))
			require.Equal(t, index+1, frame.Params.Sequence)
			require.Nil(t, frame.Params.Total)
			require.Empty(t, frame.Result.Content)
			require.NotContains(t, frame.Params.Message, "private canary")
		}
		require.NotEmpty(t, frames[len(frames)-1].ID)
		return frames
	}
	stream := func(actor, name string, args any) []mcpToolProgressFrame {
		return call(actor, name, args, "9007199254740993", "application/json, text/event-stream", nil)
	}
	content := func(frames []mcpToolProgressFrame) map[string]any {
		require.False(t, frames[len(frames)-1].Result.IsError)
		require.Empty(t, frames[len(frames)-1].Error)
		return frames[len(frames)-1].Result.Content
	}
	hasStages := func(frames []mcpToolProgressFrame, stages ...string) {
		for _, stage := range stages {
			found := false
			for _, frame := range frames {
				found = found || strings.HasPrefix(frame.Params.Message, stage)
			}
			require.True(t, found, stage)
		}
	}
	if isolation {
		remember := func(owner, space, label string) string {
			result := content(stream(owner, "remember", map[string]any{"target_space": space, "idempotency_key": uuid.NewString(), "evidence": []any{map[string]any{"content": "PostgreSQL progress " + label, "source_type": "manual", "force_insert": true}}}))
			return result["evidence"].([]any)[0].(map[string]any)["evidence_id"].(string)
		}
		own := remember(a, "private", "orchard")
		other := remember(b, "private", "warehouse")
		shared := remember(a, "team_shared", "garden")
		foreign := remember(c, "team_shared", "meadow")
		check := func(actor string, want ...string) {
			result := content(stream(actor, "recall_memory", map[string]any{"query": "PostgreSQL progress", "limit": 10}))
			require.NotEmpty(t, result["recall_id"])
			require.NotContains(t, result, "suggested_actions")
			var ids []string
			for _, row := range result["results"].([]any) {
				ids = append(ids, row.(map[string]any)["evidence_id"].(string))
			}
			require.ElementsMatch(t, want, ids)
		}
		check(a, own, shared)
		check(b, other, shared)
		check(c, foreign)
		var private uuid.UUID
		for _, space := range actors[a].AllowedSpaces {
			if space.Kind == domain.MemorySpacePrivate {
				private = space.ID
			}
		}
		require.NotEqual(t, uuid.Nil, private)
		require.NoError(t, rls.WithSystemTx(t.Context(), admin, func(tx *gorm.DB) error {
			return tx.Exec("UPDATE memory_spaces SET generation=generation+1,lifecycle_state='sealed',sealed_at=now(),updated_at=now() WHERE id=?", private).Error
		}))
		check(a, shared)
		check(b, other, shared)
		resp, err := server.Client().Do(request(t.Context(), a, "submit_recall_session_feedback", map[string]any{}, "", "application/json, text/event-stream"))
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Contains(t, string(data), "tool_not_available")
		require.Contains(t, string(data), "-32601")
		var absent bool
		require.NoError(t, admin.Raw("SELECT to_regclass('recall_feedback_events') IS NULL AND to_regclass('recall_outcomes') IS NULL AND to_regclass('recall_rerank_outcomes') IS NULL").Row().Scan(&absent))
		require.True(t, absent)
		require.NotContains(t, logs.String(), "recall_snapshot")
		return
	}
	seedArgs := map[string]any{"target_space": "private", "idempotency_key": uuid.NewString(), "evidence": []any{map[string]any{"content": "private canary PostgreSQL progress", "source_type": "manual", "force_insert": true}}}
	t.Run("tenant overrides rejected before providers or publication", func(t *testing.T) {
		for _, extra := range []map[string]any{
			{"profile_id": b}, {"team_id": actors[c].TeamID}, {"team_id": actors[c].TeamID, "profile_id": c},
		} {
			args := maps.Clone(seedArgs)
			maps.Copy(args, extra)
			req := request(t.Context(), a, "remember", args, "", "application/json, text/event-stream")
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			require.Contains(t, string(body), `"code":-32602`)
			require.Contains(t, string(body), `"code":"tenant_override"`)
		}
		require.Zero(t, provider.partitions.Load())
		require.Zero(t, provider.calls.Load())
		require.Zero(t, embedder.calls.Load())
		assertRememberProcessorIntegrationCanonicalCounts(t, admin, rls, actors[a].TeamID, 0)
		assertRememberProcessorIntegrationCanonicalCounts(t, admin, rls, actors[c].TeamID, 0)
	})
	seed := content(stream(a, "remember", seedArgs))
	id := seed["evidence"].([]any)[0].(map[string]any)["evidence_id"].(string)
	sessionArgs := session.Request{Framework: "progress", AppName: "integration", UserID: "private canary", SessionID: uuid.NewString(), IdempotencyKey: uuid.NewString(), Events: []session.Event{{EventID: "one", Text: "I use PostgreSQL. [tool:regenerate]"}}}
	ingested := stream(a, "ingest_session", sessionArgs)
	require.Equal(t, "completed", content(ingested)["processing_state"])
	require.Equal(t, "stored", content(ingested)["memory_outcome"])
	hasStages(ingested, "Checking session ownership", "Preparing extraction windows", "Extracting exact session excerpts", "Regenerating session excerpts", "Saving validated session excerpts", "Committing", "Preparing result")
	replay := stream(a, "ingest_session", sessionArgs)
	require.Equal(t, content(ingested), content(replay))
	hasStages(replay, "Returning saved result")
	require.Len(t, replay, 6)
	recalled := stream(a, "recall_memory", map[string]any{"query": "PostgreSQL progress", "limit": 10})
	hasStages(recalled, "Preparing Recall policy", "Preparing query embedding", "Searching authorized Evidence", "Reading authorized Evidence")
	require.NotEmpty(t, content(recalled)["recall_id"])
	require.NotContains(t, content(recalled), "suggested_actions")
	traced := stream(a, "trace_memory", map[string]any{"evidence_id": id})
	hasStages(traced, "Validating input", "Reading the authorized Evidence trace", "Preparing result")
	require.Equal(t, id, content(traced)["evidence"].(map[string]any)["evidence_id"])
	for _, mode := range []struct{ token, accept string }{{"0", "application/json"}, {"", "application/json, text/event-stream"}} {
		frames := call(a, "trace_memory", map[string]any{"evidence_id": id}, mode.token, mode.accept, nil)
		require.Len(t, frames, 1)
		require.Equal(t, content(traced), content(frames))
	}
	t.Run("concurrent same-token actors", func(t *testing.T) {
		var workers sync.WaitGroup
		for _, actor := range []string{a, b, c} {
			workers.Add(1)
			go func() {
				defer workers.Done()
				frames := stream(actor, "trace_memory", map[string]any{"evidence_id": id})
				require.Equal(t, actor != a, frames[len(frames)-1].Result.IsError)
			}()
		}
		workers.Wait()
	})
	t.Run("actual provider capacity wait", func(t *testing.T) {
		gate := modelprovider.NewConcurrencyGate(1)
		require.NoError(t, modelprovider.AcquireConcurrency(t.Context(), gate))
		transport.gate = gate
		defer func() { transport.gate = nil }()
		args := sessionArgs
		args.SessionID, args.IdempotencyKey = uuid.NewString(), uuid.NewString()
		var once sync.Once
		release := func() { once.Do(func() { modelprovider.ReleaseConcurrency(gate) }) }
		defer release()
		frames := call(a, "ingest_session", args, "0", "application/json, text/event-stream", func(frame mcpToolProgressFrame) {
			if frame.Params.Message == "Waiting for session extraction provider capacity" {
				release()
			}
		})
		require.Equal(t, "completed", content(frames)["processing_state"])
		hasStages(frames, "Waiting for session extraction provider capacity")
	})
	t.Run("query embedding capacity and existing retry", func(t *testing.T) {
		gate := modelprovider.NewConcurrencyGate(1)
		require.NoError(t, modelprovider.AcquireConcurrency(t.Context(), gate))
		embedder.gate = gate
		embedder.retries.Store(0)
		defer func() { embedder.gate = nil }()
		var once sync.Once
		release := func() { once.Do(func() { modelprovider.ReleaseConcurrency(gate) }) }
		defer release()
		frames := call(a, "recall_memory", map[string]any{"query": "PostgreSQL progress [progress:retry]"}, "0", "application/json, text/event-stream", func(frame mcpToolProgressFrame) {
			if frame.Params.Message == "Waiting for query embedding provider capacity" {
				release()
			}
		})
		content(frames)
		hasStages(frames, "Waiting for query embedding provider capacity", "Waiting before retrying query embedding provider", "Calling query embedding provider")
	})
	t.Run("native PostgreSQL retraction lock", func(t *testing.T) {
		tx := admin.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		var blockerPID int
		require.NoError(t, tx.Raw(`SELECT pg_backend_pid()`).Scan(&blockerPID).Error)
		require.NoError(t, tx.Exec(`SELECT fragment_id FROM evidence_fragments WHERE team_id=?::uuid AND fragment_id=?::uuid FOR UPDATE`, actors[a].TeamID, id).Error)
		args := map[string]any{"evidence_ids": []string{id}, "reason": "progress lock", "idempotency_key": uuid.NewString()}
		var once sync.Once
		var releaseErr error
		release := func() { once.Do(func() { releaseErr = tx.Rollback().Error }) }
		defer release()
		frames := call(a, "retract_evidence", args, "0", "application/json, text/event-stream", func(frame mcpToolProgressFrame) {
			if frame.Params.Message == "Applying Evidence retraction" {
				require.Eventually(t, func() bool {
					var waiting int64
					err := admin.Raw(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND ? = ANY(pg_blocking_pids(pid))`, blockerPID).Scan(&waiting).Error
					return err == nil && waiting > 0
				}, 5*time.Second, 10*time.Millisecond)
				release()
			}
		})
		require.NoError(t, releaseErr)
		require.Equal(t, "completed", content(frames)["processing_state"])
		require.Equal(t, content(frames), content(stream(a, "retract_evidence", args)))
	})
	t.Run("cancellation while waiting for extraction capacity", func(t *testing.T) {
		gate := modelprovider.NewConcurrencyGate(1)
		require.NoError(t, modelprovider.AcquireConcurrency(t.Context(), gate))
		transport.gate = gate
		defer func() { modelprovider.ReleaseConcurrency(gate); transport.gate = nil }()
		args := sessionArgs
		args.SessionID, args.IdempotencyKey = uuid.NewString(), uuid.NewString()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		response, err := server.Client().Do(request(ctx, a, "ingest_session", args, "0", "application/json, text/event-stream"))
		require.NoError(t, err)
		defer response.Body.Close()
		seenWait := false
		_, err = readMCPToolProgress(response.Body, func(frame mcpToolProgressFrame) {
			if frame.Params.Message == "Waiting for session extraction provider capacity" {
				seenWait = true
				cancel()
			}
		})
		require.Error(t, err)
		require.True(t, seenWait)
		var submission string
		require.Eventually(t, func() bool {
			var state string
			err := rls.WithSystemTx(t.Context(), admin, func(tx *gorm.DB) error {
				return tx.Raw(`SELECT submission_id::text, result->>'processing_state' FROM session_submissions WHERE team_id=?::uuid AND idempotency_key=?`, actors[a].TeamID, args.IdempotencyKey).Row().Scan(&submission, &state)
			})
			return err == nil && state == "failed"
		}, 5*time.Second, 10*time.Millisecond)
		var count int64
		require.NoError(t, rls.WithSystemTx(t.Context(), admin, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT count(*) FROM evidence_fragments WHERE team_id=?::uuid AND ingest_id=?::uuid`, actors[a].TeamID, submission).Scan(&count).Error
		}))
		require.Zero(t, count)
	})
	t.Run("unavailable progress delivery preserves actual tool outcome", func(t *testing.T) {
		req := request(t.Context(), a, "trace_memory", map[string]any{"evidence_id": id}, "0", "application/json, text/event-stream")
		recorder := httptest.NewRecorder()
		server.Config.Handler.ServeHTTP(recorder, req)
		frames, err := readMCPToolProgress(recorder.Body, nil)
		require.NoError(t, err)
		require.Len(t, frames, 1)
		require.Equal(t, content(stream(a, "trace_memory", map[string]any{"evidence_id": id})), content(frames))
		require.Contains(t, logs.String(), "mcp_progress_delivery_failed")
		require.Contains(t, logs.String(), "write_deadline_unsupported")
	})

	require.NotContains(t, logs.String(), "feedback_snapshot")
	require.Contains(t, logs.String(), "mcp_progress_delivered")
	require.Contains(t, logs.String(), `"write_budget_ms":100`)
	for _, credential := range []string{a, b, c} {
		require.NotContains(t, logs.String(), "Bearer "+credential)
	}
}
