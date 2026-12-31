//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	appconfig "github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/embedding"
	decisionprovider "github.com/markhuangai/dense-mem/internal/provider/decision"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	searchmaintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"

	"github.com/stretchr/testify/require"
)

type interleavingDecisions struct{}

func (interleavingDecisions) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "interleaving", Provider: domain.DecisionProviderStatus{MaxInputTokens: 128000, MaxQuestionInputTokens: 128000},
		Effective: domain.DecisionTasks{TopicAssignment: true, CommunityPlacement: true}}, nil
}

type maintenanceHTTPCounts struct{ requests, questions, vectors atomic.Int32 }

func maintenanceHTTPProviders(t *testing.T, merge bool, during func()) (*decisionprovider.Provider, *embedding.OpenAIEmbeddingProvider, *maintenanceHTTPCounts) {
	t.Helper()
	counts := &maintenanceHTTPCounts{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Questions []modelprovider.DecisionQuestion `json:"questions"`
			Input     json.RawMessage                  `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			counts.vectors.Add(1)
			var texts []string
			if err := json.Unmarshal(request.Input, &texts); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			var data []map[string]any
			for i := range texts {
				data = append(data, map[string]any{"index": i, "embedding": []int{1, 0, 0}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "model": "fixture-embedding", "usage": map[string]int{"prompt_tokens": 10, "total_tokens": 10}})
			return
		}
		if counts.requests.Add(1) == 1 && during != nil {
			during()
		}
		counts.questions.Add(int32(len(request.Questions)))
		var answers []map[string]any
		for _, q := range request.Questions {
			answer := map[string]any{"name": q.Name, "type": q.Type}
			if q.Type == modelprovider.DecisionChoice {
				var dist []map[string]any
				for _, option := range q.Choices {
					score := 0
					if option.Value == "standalone" {
						score = 1
					}
					dist = append(dist, map[string]any{"value": option.Value, "probability": score})
				}
				answer["choice"], answer["confidence"], answer["probabilities"] = "standalone", 1, dist
			} else {
				answer["probability"] = 0.01
				if merge || strings.Contains(q.Name, "match_") {
					answer["probability"] = 0.99
				}
			}
			answers = append(answers, answer)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "fixture", "answers": answers, "usage": map[string]int{"input_tokens": 100, "output_tokens": 2, "total_tokens": 102}})
	}))
	t.Cleanup(server.Close)
	protector := observability.NewCredentialProtector("fixture-http-token")
	logger := observability.NewConsoleWithProtector(observability.LevelTrace, protector, io.Discard)
	decisions, err := decisionprovider.New(appconfig.DecisionProviderConfig{Provider: "openai", APIURL: server.URL, APIKey: "fixture-http-token", Model: "fixture", MaxInputTokens: 128000, MaxQuestionInputTokens: 128000, TimeoutSeconds: 20, MaxConcurrency: 1}, maintenanceFixtureLimits().Tokenizer, server.Client(), logger, protector, nil)
	require.NoError(t, err)
	vectors := embedding.NewOpenAIEmbeddingProvider(&appconfig.Config{AIAPIURL: server.URL, AIAPIKey: "fixture-http-token", AIEmbeddingModel: "fixture-embedding", AIEmbeddingDimensions: 3, AIEmbeddingTimeoutSeconds: 5}, server.Client())
	return decisions, vectors, counts
}

func TestTopicMaintenanceFiveStageInterleaving(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := context.Background()
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	first, second := testTopic("scheduler-database"), testTopic("scheduler-storage")
	revalidationPublish(t, f, topic.Change{Record: first}, topic.Change{Record: second})
	for i := range topic.MaxOrganizationSources + 1 {
		text := fmt.Sprintf("Scheduler database observation %d.", i)
		source := f.organizationEvidence(t, 0, text, nil)
		document, err := f.knowledge.UpsertSearchDocument(ctx, knowledge.UpsertSearchDocumentInput{TeamID: f.team, OwnerProfileID: f.owners[0],
			SourceKind: "evidence", SourceID: source.ID, SourceVersion: 1, DocumentText: text,
			SpaceID: f.space, SpaceGeneration: f.generation, SpaceKind: "team_shared"})
		require.NoError(t, err)
		loaded, err := f.knowledge.LoadSearchDocumentsForEmbedding(ctx, knowledge.LoadSearchDocumentsForEmbeddingInput{TeamID: f.team,
			OwnerProfileID: f.owners[0], SearchDocumentIDs: []string{document.SearchDocumentID}})
		require.NoError(t, err)
		require.Len(t, loaded, 1)
		item := loaded[0]
		err = f.knowledge.CompleteSearchDocumentsWithEmbeddings(ctx, knowledge.CompleteSearchDocumentsWithEmbeddingsInput{TeamID: f.team,
			OwnerProfileID: f.owners[0], Documents: []knowledge.SearchDocumentEmbedding{{SearchDocumentID: item.SearchDocumentID,
				DocumentHash: item.DocumentHash, SourceVersion: item.SourceVersion, DocumentVersion: item.DocumentVersion,
				ProjectionFormat: item.ProjectionFormat, ProjectionGenerationID: item.ProjectionGenerationID,
				EmbeddingContractID: item.EmbeddingContractID, EmbeddingDimensions: item.EmbeddingDimensions,
				Embedding: []float32{1, 0, 0}, SpaceID: item.SpaceID, SpaceGeneration: item.SpaceGeneration}}})
		require.NoError(t, err)
	}
	config := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, config)
	limits := maintenanceFixtureLimits()
	transport, structuredCalls := cohortTopicTransport(t, window.Policy.Model)
	decisions, vectors, counts := maintenanceHTTPProviders(t, false, nil)
	settings := interleavingDecisions{}
	var elapsed time.Duration
	restart := func() *organization.MaintenanceService {
		service := organization.NewMaintenanceService(organization.MaintenanceDependencies{
			Now: func() time.Time { return time.Now().UTC().Add(elapsed) }, Repository: f.store, Config: config, DefaultModel: window.Policy.Model, ProviderTimeout: time.Minute,
			Organizer: func(model string, contextWindow int64, accounting assessment.AttemptAccounting) *organization.Service {
				organizer, _ := organizationFixtureServiceWithAccounting(t, f, nil, nil, model, limits, accounting, int(contextWindow))
				return organizer
			},
		})
		assigner := organization.NewAssignmentService(f.store, config, transport, decisions, limits, window.Policy.Model, nil)
		service.WithTopicProcessing(assigner, f.store, f.store, organization.CommunityAssessor{Transport: transport, Limits: limits, Decisions: decisions, Settings: settings}, settings)
		service.WithTopicEmbeddings(f.store, vectors, time.Minute)
		return service
	}
	service := restart()
	for turn := range 5 {
		progress, err := service.RunTurn(ctx)
		require.NoError(t, err, "stage turn %d", turn)
		require.True(t, progress)
		if turn == 0 {
			status, err := service.Status(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, status.Counts.Pending, "assignment work must remain while later stages run")
		}
		if turn == 1 {
			var count int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_embeddings WHERE team_id=?::uuid`, f.team).Row().Scan(&count))
			require.Equal(t, 2, count)
		}
	}
	var kinds []string
	require.NoError(t, f.admin.Raw(`SELECT batch_kind FROM topic_maintenance_batches WHERE team_id=?::uuid ORDER BY created_at,batch_id`, f.team).Scan(&kinds).Error)
	require.Equal(t, []string{"assignment", "topic_embedding", "consolidation", "community", "equivalence"}, kinds)
	status, err := service.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Counts.Pending)
	require.EqualValues(t, 20, status.Equivalence.Completed)
	for range 30 {
		progress, err := service.RunTurn(ctx)
		require.NoError(t, err)
		if !progress {
			break
		}
	}
	before, err := service.Status(ctx)
	require.NoError(t, err)
	require.True(t, before.CoverageComplete)
	snapshot := func() [4]int32 {
		return [4]int32{counts.requests.Load(), counts.questions.Load(), counts.vectors.Load(), structuredCalls.Load()}
	}
	baseline := snapshot()
	require.Positive(t, baseline[0])
	require.Positive(t, baseline[1])
	require.Positive(t, baseline[2])
	var batches int
	require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_batches").Row().Scan(&batches))
	for _, cadence := range []int{12, 24, 12} {
		_, err = config.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceCadenceHours: fmt.Sprint(cadence)}, "control", "", "")
		require.NoError(t, err)
		// Advance beyond both cadence choices without rewriting historical windows.
		elapsed += 72 * time.Hour
		ctx = modelprovider.WithPromptCache(ctx, modelprovider.PromptCache{Enabled: cadence == 12, Verified: true, Revision: fmt.Sprint(cadence)})
		service = restart()
		require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_teams SET next_discovery_at=clock_timestamp() WHERE team_id=?::uuid`, f.team).Error)
		for range 5 {
			progress, err := service.RunTurn(ctx)
			require.NoError(t, err)
			if !progress {
				break
			}
		}
		after, err := service.Status(ctx)
		require.NoError(t, err)
		require.NotNil(t, after.Window)
		require.Equal(t, cadence, after.Window.Policy.CadenceHours)
		require.Zero(t, after.Window.Usage)
		require.Empty(t, after.Window.Stages)
		require.Equal(t, before.Usage, after.Usage)
		require.Equal(t, baseline, snapshot(), "settled work must not reach any HTTP transport")
		var actual int
		require.NoError(t, f.admin.Raw("SELECT count(*) FROM topic_maintenance_batches").Row().Scan(&actual))
		require.Equal(t, batches, actual, "database reconciliation should not create empty assessment batches")
		require.True(t, after.CoverageComplete)
	}
	// Each exchange needs all its participants, even after its window expires.
	for _, loss := range []struct{ stage, query string }{
		{"assignment", `DELETE FROM topic_assignment_outcomes WHERE ctid=(SELECT o.ctid FROM topic_assignment_outcomes o JOIN topic_maintenance_attempts a ON a.batch_id=o.operation_id AND o.evidence_id::text=ANY(a.participants) WHERE o.team_id=?::uuid ORDER BY cardinality(a.participants) DESC LIMIT 1)`},
		{"community", `DELETE FROM community_placement_outcomes WHERE ctid=(SELECT o.ctid FROM community_placement_outcomes o JOIN topic_maintenance_attempts a ON a.batch_id=o.operation_id AND o.topic_id::text=ANY(a.participants) WHERE o.team_id=?::uuid ORDER BY cardinality(a.participants) DESC LIMIT 1)`},
	} {
		beforeLoss, _ := runnerMaintenanceSnapshot(t, f)
		lost := f.admin.Exec(loss.query, f.team)
		require.NoError(t, lost.Error)
		require.EqualValues(t, 1, lost.RowsAffected, loss.stage)
		afterLoss, _ := runnerMaintenanceSnapshot(t, f)
		require.Len(t, afterLoss.ProviderAttempts, len(beforeLoss.ProviderAttempts))
		rejected := false
		for i, a := range afterLoss.ProviderAttempts {
			if beforeLoss.ProviderAttempts[i].Terminal && !a.Terminal {
				rejected = true
			}
		}
		require.True(t, rejected, loss.stage)
	}
}

func TestOntologyMaintenanceParallelSchedulerFillsAvailableSlots(t *testing.T) {
	for _, limits := range [][2]int{{1, 1}, {4, 1}, {4, 4}, {8, 8}} {
		t.Run(fmt.Sprintf("global-%d-team-%d", limits[0], limits[1]), func(t *testing.T) {
			f := newOrganizationFixture(t)
			for i := range limits[1]*topic.MaxOrganizationSources + 1 {
				f.organizationEvidence(t, i%len(f.owners), fmt.Sprintf("Slot fill source %d.", i), nil)
			}
			config := schedulerConfig(t, f, limits[0], limits[1])
			m := &schedulerMeasurement{started: time.Now(), MaxTeamAdmitted: map[string]int{}}
			gate, firstGate, entered := make(chan struct{}), make(chan struct{}), make(chan struct{}, 100)
			var once, firstOnce sync.Once
			releaseFirst := func() { firstOnce.Do(func() { close(firstGate) }) }
			release := func() { releaseFirst(); once.Do(func() { close(gate) }) }
			firstProvider := schedulerProvider(m, f, entered, firstGate)
			otherProvider := schedulerProvider(m, f, entered, gate)
			var dispatched atomic.Int32
			var batchProviders sync.Map
			service, _ := schedulerFixtureService(t, f, config, func(ctx context.Context) {
				batchID := observability.ExchangeScopeFromContext(ctx).BatchID
				batch, _ := batchProviders.LoadOrStore(batchID, &sync.Once{})
				batch.(*sync.Once).Do(func() {
					if dispatched.Add(1) == 1 {
						firstProvider()
					} else {
						otherProvider()
					}
				})
			})
			canonical := schedulerCanonical(t, f)
			_, stop := startScheduler(t, service, release, 1)
			defer stop()
			for range limits[1] {
				select {
				case <-entered:
				case <-time.After(30 * time.Second):
					t.Fatal("refused preparation did not retry after lease transfer")
				}
			}
			m.mu.Lock()
			overlap, maxAdmitted := m.MaxProviderOverlap, m.MaxAdmitted
			errors := append([]string(nil), m.Errors...)
			m.mu.Unlock()
			require.Equal(t, limits[1], overlap)
			require.LessOrEqual(t, maxAdmitted, limits[0])
			require.Empty(t, errors)
			if limits[1] > 1 {
				releaseFirst()
				select {
				case <-entered:
				case <-time.After(30 * time.Second):
					t.Fatal("released slot was not refilled while other providers remained blocked")
				}
				select {
				case <-gate:
					t.Fatal("the independent provider blockers were released before refill")
				default:
				}
				m.mu.Lock()
				providers, maxAdmitted := m.providers, m.MaxAdmitted
				errors := append([]string(nil), m.Errors...)
				m.mu.Unlock()
				require.Equal(t, limits[1], providers)
				require.LessOrEqual(t, maxAdmitted, limits[0])
				require.Empty(t, errors)
			}
			stop()
			schedulerAssertDrained(t, f)
			require.Equal(t, canonical, schedulerCanonical(t, f))
		})
	}
}

func TestOntologyMaintenanceParallelSchedulerDrainControls(t *testing.T) {
	for _, action := range []string{"pause", "disable", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f := newOrganizationFixture(t)
			concurrencySources(t, f)
			config := schedulerConfig(t, f, 4, 4)
			gate, entered := make(chan struct{}), make(chan struct{})
			var releaseOnce, entryOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(gate) }) }
			service, _ := schedulerFixtureService(t, f, config, func(context.Context) { entryOnce.Do(func() { close(entered) }); <-gate })
			canonical := schedulerCanonical(t, f)
			ctx, stop := startScheduler(t, service, release, 1)
			defer stop()
			select {
			case <-entered:
			case <-time.After(30 * time.Second):
				t.Fatal("provider did not enter before control")
			}
			if action == "pause" {
				_, err := f.store.MaintenanceCommand(context.Background(), domain.TopicMaintenanceCommand{OperationKey: "evidence-pause", Action: "pause"}, time.Now(), nil)
				require.NoError(t, err)
			} else if action == "disable" {
				_, err := config.UpdateTopicMaintenanceSettings(context.Background(), map[string]string{domain.AppConfigTopicMaintenanceEnabled: "false"}, "control", "", "")
				require.NoError(t, err)
			}
			var before int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_attempts`).Row().Scan(&before))
			if action == "cancel" {
				joined := make(chan struct{})
				go func() { stop(); close(joined) }()
				<-ctx.Done()
				select {
				case <-joined:
				case <-time.After(10 * time.Second):
					t.Fatal("scheduler did not join cancelled work")
				}
			} else {
				release()
				require.Eventually(t, func() bool {
					var active int
					err := f.admin.Raw(`SELECT count(*) FROM topic_maintenance_batches WHERE status='running'`).Row().Scan(&active)
					return err == nil && active == 0
				}, 10*time.Second, 10*time.Millisecond)
				stop()
				var after int
				require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_attempts`).Row().Scan(&after))
				require.Equal(t, before, after, "stopped admission cannot create a new provider attempt")
			}
			schedulerAssertDrained(t, f)
			require.Equal(t, canonical, schedulerCanonical(t, f))
		})
	}
}
