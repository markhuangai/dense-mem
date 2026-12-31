//go:build integration

package serverapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	assignment "github.com/markhuangai/dense-mem/internal/topics/assignment"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/assessor"
	auditapp "github.com/markhuangai/dense-mem/internal/audit"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	densehttp "github.com/markhuangai/dense-mem/internal/http"
	"github.com/markhuangai/dense-mem/internal/http/handler"
	"github.com/markhuangai/dense-mem/internal/http/middleware"
	knowledgepg "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/markhuangai/dense-mem/internal/recall"
	recallpg "github.com/markhuangai/dense-mem/internal/recall/postgres"
	remember "github.com/markhuangai/dense-mem/internal/remember/service"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	searchapp "github.com/markhuangai/dense-mem/internal/search"
	searchpg "github.com/markhuangai/dense-mem/internal/search/postgres"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspg "github.com/markhuangai/dense-mem/internal/settings/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	assessmentfixture "github.com/markhuangai/dense-mem/internal/testfixture/assessment"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	topicpg "github.com/markhuangai/dense-mem/internal/topics/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type runnerServiceFixture struct {
	admin          *gorm.DB
	native         *evalharness.Native
	manifest       evalharness.Manifest
	mcp            *httptest.Server
	control        *httptest.Server
	maintenance    *organization.MaintenanceService
	topicStore     *topicpg.Store
	provider       *runnerRememberAssessor
	reconciliation searchapp.SearchReconciliationService
}

func newRunnerServiceFixture(t *testing.T) *runnerServiceFixture {
	t.Helper()
	return newRunnerServiceFixtureAtMigration(t, "")
}

func newRunnerServiceFixtureAtMigration(t *testing.T, step string) *runnerServiceFixture {
	t.Helper()
	return runnerFixtureWithDecision(t, step, true, false, nil)
}

type runnerRecallTraffic struct {
	throttleAssignment                 atomic.Bool
	multiHop                           bool
	rerank, decisionHop, generationHop atomic.Int32
}

func (p *runnerRecallTraffic) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	switch req.Workload {
	case "recall_reranking":
		p.rerank.Add(1)
	case observability.AIOperationRecallAssessment:
		p.decisionHop.Add(1)
	}
	// Reuse the deterministic provider answers, never its settings snapshot.
	return new(headingDecisionProvider).Decide(ctx, req)
}

func runnerFixtureWithDecision(t *testing.T, step string, configured, failAssignment bool, traffic *runnerRecallTraffic) *runnerServiceFixture {
	t.Helper()
	admin, app, rls, cleanup := setupRememberProcessorIntegrationDBAtMigration(t, step)
	t.Cleanup(cleanup)
	ctx := context.Background()
	teamID, ownerID := uuid.New(), uuid.New()
	require.NoError(t, accesspg.NewTeamRepository(admin, rls).Create(ctx, &domain.Team{ID: teamID, Name: "runner-" + uuid.NewString()}))
	credential := &domain.Credential{ID: ownerID, TeamID: teamID, Name: "runner owner", KeyHash: "synthetic", KeyPrefix: strings.ReplaceAll(ownerID.String(), "-", "")[:24], KeySuffix: "owner", Scopes: []string{"read", "write"}}
	require.NoError(t, testfixture.CreateLegacyCredential(ctx, admin, rls, credential))
	model, dimensions := ensureRememberProcessorIntegrationSearchContract(t, admin, rls)
	store := knowledgepg.NewStore(app, rls)
	provider := &runnerRememberAssessor{failures: 1}
	embedder := rememberProcessorIntegrationSearchEmbedder{model: model, dimensions: dimensions}
	writer := remember.NewService(remember.Dependencies{Synchronous: remember.NewSynchronousProcessor(remember.ProcessorDependencies{Ledger: store, Assessor: provider, EmbeddingExecutor: semanticwrite.NewProviderExecutor(embedder), Limits: assessor.DefaultSemanticAssessmentLimits()})})
	actorCtx := requestctx.WithActor(ctx, requestctx.Actor{TeamID: teamID, OwnerID: credential.OwnerID, IdentityID: credential.ActorIdentityID, MembershipID: credential.MembershipID, CredentialID: &credential.ID, AuthMethod: "api_key", Role: credential.Role, Grants: credential.Scopes, AllowedSpaces: credential.MemorySpaces()})
	actor, ok := requestctx.ActorFromContext(actorCtx)
	require.True(t, ok)
	search := searchpg.NewStore(app, rls)
	audit := auditapp.New(auditpg.NewStore(app, rls))
	providerStatus := domain.DecisionProviderStatus{Provider: "disabled"}
	if configured {
		providerStatus = domain.DecisionProviderStatus{Configured: true, Provider: "openai", Model: "gpt-6-luna", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000}
	}
	configuration := settings.NewAppConfigServiceWithDecisions(settingspg.NewAppConfigRepository(app, rls), audit, settings.DecisionSettingsOptions{Provider: providerStatus})
	if traffic != nil && traffic.multiHop {
		_, err := configuration.UpdateRecallSettings(ctx, "true", "control", "", "")
		require.NoError(t, err)
	}
	_, err := configuration.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceEnabled: "true", domain.AppConfigTopicMaintenanceModel: "runner-ontology", domain.AppConfigTopicMaintenanceContextWindow: "300000", domain.AppConfigTopicMaintenanceConcurrency: "4", domain.AppConfigTopicMaintenanceTeamConcurrency: "4"}, "control", "", "")
	require.NoError(t, err)
	topicStore := topicpg.NewStore(app, rls)
	policy, err := configuration.TopicMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	_, err = topicStore.EnsureMaintenanceWindow(ctx, policy, time.Now())
	require.NoError(t, err)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			Messages []modelprovider.Message `json:"messages"`
			Format   struct {
				Schema struct{ Name string } `json:"json_schema"`
			} `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil || len(envelope.Messages) < 2 {
			http.Error(w, "invalid provider request", 400)
			return
		}
		if traffic != nil && envelope.Format.Schema.Name == observability.AIOperationRecallAssessment {
			traffic.generationHop.Add(1)
			fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"round\":1,\"option\":\"sufficient\"}"}}]}`)
			return
		}
		if traffic != nil && envelope.Format.Schema.Name == "topic_assignment_v1" && traffic.throttleAssignment.CompareAndSwap(true, false) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "temporary rate limit", http.StatusTooManyRequests)
			return
		}
		if failAssignment && envelope.Format.Schema.Name == "topic_assignment_v1" {
			http.Error(w, "controlled assignment failure", http.StatusBadRequest)
			return
		}
		body, err := runnerTopicProcessResponse(envelope.Format.Schema.Name, []byte(envelope.Messages[1].Content))
		if err != nil {
			t.Error(err)
			http.Error(w, "invalid topic fixture request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": string(body)}}}})
	}))
	t.Cleanup(upstream.Close)
	transport := structured.NewOpenAI(&config.Config{AIVerifierAPIURL: upstream.URL, AIVerifierAPIKey: "synthetic", AIVerifierModel: "runner-ontology"}, upstream.Client())
	limits := assessor.DefaultSemanticAssessmentLimits()
	var maintenanceStore topicMaintenanceStore = topicStore
	if step != "" {
		maintenanceStore = legacyRunnerTopicStore{Store: topicStore, db: app, rls: rls}
	}
	maintenance := buildTopicMaintenance(maintenanceStore, configuration, transport, limits, "runner-ontology", 0, 0, audit, nil, organization.MaintenanceDiagnosticCapture{})
	assignment := organization.NewAssignmentService(topicStore, configuration, transport, nil, limits, "runner-ontology", nil)
	maintenance.WithTopicEmbeddings(topicStore, runnerTopicEmbedder{embedder}, time.Minute)
	maintenance.WithTopicProcessing(assignment, topicStore, topicStore, organization.CommunityAssessor{Transport: transport, Limits: limits}, nil)
	_, err = maintenance.Command(ctx, domain.TopicMaintenanceCommand{Action: "pause", OperationKey: uuid.NewString()}, "", "")
	require.NoError(t, err)
	recallStore := recallpg.NewStore(app, rls, search, recallpg.LoadRecallEvidenceConflictRecords).
		WithOrganizationReader(func() recallpg.OrganizationReader { return topicStore.NewRecallReader() }).
		WithTopics(topicStore.NewTopicReader())
	deps := recall.RecallDependencies{Search: recallStore, Provider: embedder, TopicMaintenanceConfig: configuration}
	if traffic != nil {
		deps.DecisionSettings = configuration
		deps.Hop = recallHopConfig(config.Config{AIVerifierModel: "runner-ontology"}, transport, limits, nil, configuration.RecallMultiHopEnabled)
		deps.Hop.Decision = providerStatus
		if configured {
			deps.Decisions = traffic
		}
	}
	reader := recall.NewRecallService(deps)
	reg, err := registry.BuildActive(registry.Dependencies{RememberBindings: registry.RememberBindings{Service: writer}, RecallBindings: registry.RecallBindings{Service: reader}})
	require.NoError(t, err)
	e := echo.New()
	e.POST("/mcp", handler.NewMCPHandler(reg, nil).HandlePost)
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCtx := requestctx.WithActor(r.Context(), actor)
		if traffic != nil {
			callCtx = requestctx.WithRecallReadAuthority(requestctx.WithAuthenticationVerified(callCtx), func(context.Context) (requestctx.Actor, error) {
				return actor, nil
			})
		}
		callCtx = middleware.SetPrincipalForTest(callCtx, &middleware.Principal{TeamID: teamID, OwnerID: actor.OwnerID, Grants: actor.Grants, AllowedSpaces: actor.AllowedSpaces})
		callCtx = middleware.SetResolvedTeamIDForTest(callCtx, teamID)
		e.ServeHTTP(w, r.WithContext(callCtx))
	}))
	t.Cleanup(mcp.Close)
	control := runnerControlServer(t, maintenance, configuration, searchapp.NewSearchConvergenceService(search, search))
	pool, err := admin.DB()
	require.NoError(t, err)
	client := &evalharness.HTTPClient{BaseURL: mcp.URL, APIKey: "fixture", Client: mcp.Client()}
	native := &evalharness.Native{DB: pool, Scope: evalharness.Scope{TeamID: teamID.String(), CredentialID: ownerID.String()}, ControlURL: control.URL, ControlToken: "runner-control", Client: client}
	if traffic != nil {
		native.RuntimeLogs = func(context.Context) error {
			native.ServerUsage = map[string]evalharness.UsageTotals{
				"recall_reranking":           {Attempts: int(traffic.rerank.Load())},
				"recall_evidence_assessment": {Attempts: int(traffic.decisionHop.Load())},
			}
			return nil
		}
	}
	require.NoError(t, native.ResolveScope(ctx))
	manifest := evalharness.Manifest{ImportWorkers: 10, Model: "runner-ontology", ContextWindowTokens: 300000, EmbeddingModel: model, EmbeddingDimensions: dimensions}
	return &runnerServiceFixture{admin: admin, native: native, manifest: manifest, mcp: mcp, control: control, maintenance: maintenance,
		topicStore: topicStore, provider: provider, reconciliation: searchapp.NewSearchReconciliationService(searchapp.SearchReconciliationDependencies{Repository: search, Projection: store, Executor: semanticwrite.NewProviderExecutor(embedder)})}
}

// The logical restore fixture exports a pre-upgrade database with maintenance
// disabled. Read its actual pause, configuration and lease state without
// querying the later work ledger. The restored database uses the current store.
type legacyRunnerTopicStore struct {
	*topicpg.Store
	db  *gorm.DB
	rls *postgres.RLS
}

func (s legacyRunnerTopicStore) MaintenanceStatus(ctx context.Context, now time.Time) (topic.MaintenanceStatus, error) {
	status := topic.MaintenanceStatus{ObservedAt: now}
	err := s.rls.WithSystemTx(ctx, s.db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT paused,(SELECT value='true' FROM app_config WHERE key=?),
 (SELECT count(*) FROM topic_maintenance_teams WHERE lease_until>?) +
 (SELECT count(*) FROM topic_maintenance_batches WHERE status='running' AND lease_until>?)
 FROM topic_maintenance_state WHERE singleton`, domain.AppConfigTopicMaintenanceEnabled, now, now).Row().Scan(&status.Paused, &status.Enabled, &status.ActiveWork)
	})
	return status, err
}

type runnerTopicEmbedder struct {
	rememberProcessorIntegrationSearchEmbedder
}

func (e runnerTopicEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, string, error) {
	if err := modelprovider.NotifyAdmission(ctx); err != nil {
		return nil, "", err
	}
	return e.rememberProcessorIntegrationSearchEmbedder.EmbedBatch(ctx, texts)
}

func runnerControlServer(t *testing.T, maintenance *organization.MaintenanceService, configuration *settings.AppConfigServiceImpl, convergence searchapp.SearchConvergenceReader) *httptest.Server {
	t.Helper()
	bindings := densehttp.ControlPortalServices{
		TopicMaintenance: maintenance, Config: configuration, Decisions: configuration, Convergence: convergence,
	}
	portal, err := densehttp.NewControlPortalServerWithServices(&config.Config{ControlPortalToken: "runner-control"}, nil, nil, nil, bindings, densehttp.HealthConfig{}, nil)
	require.NoError(t, err)
	control := httptest.NewServer(portal)
	t.Cleanup(control.Close)
	return control
}

type runnerRememberAssessor struct {
	rememberProcessorIntegrationRegistrationAssessor
	failures int
}

func (p *runnerRememberAssessor) Complete(ctx context.Context, wire modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	if wire.SchemaName == assessor.PartitionSchemaName {
		return partitionFixtureComplete(wire)
	}
	if p.failures > 0 {
		p.failures--
		p.calls++
		return modelprovider.StructuredResult{}, &modelprovider.ProviderError{
			Provider: "runner-fixture", FailureClass: modelprovider.ProviderFailureClassHTTPServer, StatusCode: http.StatusServiceUnavailable,
		}
	}
	request, err := assessmentfixture.Request(wire)
	if err != nil {
		return modelprovider.StructuredResult{}, err
	}
	if !strings.HasPrefix(request.Evidence[0].Content, "PostgreSQL stores durable memory for") {
		return p.rememberProcessorIntegrationRegistrationAssessor.Complete(ctx, wire)
	}
	p.calls++
	reply := rememberProcessorIntegrationAssessmentResponse(request)
	for _, group := range request.EvidenceEquivalenceCandidates {
		for _, candidate := range group.Candidates {
			if candidate.Content != "Project Alpha stores durable memory in PostgreSQL." {
				continue
			}
			for index := range reply.EvidenceEquivalenceResults {
				result := &reply.EvidenceEquivalenceResults[index]
				if result.EvidenceID == group.EvidenceID {
					result.Action, result.CandidateEvidenceID = "reuse", &candidate.EvidenceID
					return assessmentfixture.Result(wire, reply)
				}
			}
		}
	}
	return modelprovider.StructuredResult{}, fmt.Errorf("paraphrase fixture has no supplied canonical candidate")
}

func runnerTopicProcessResponse(schema string, content []byte) ([]byte, error) {
	switch schema {
	case "topic_assignment_v1":
		var input struct {
			RequestID string             `json:"request_id"`
			Text      string             `json:"evidence"`
			Topics    []assignment.Topic `json:"topics"`
		}
		if err := json.Unmarshal(content, &input); err != nil {
			return nil, err
		}
		matches, proposals := []map[string]string{}, []map[string]string{}
		if len(input.Topics) > 0 {
			matches = append(matches, map[string]string{"id": input.Topics[0].ID, "quote": input.Text})
		} else {
			proposals = append(proposals, map[string]string{
				"label": "runner-storage", "description": "Runner fixture classification", "quote": input.Text,
			})
		}
		return json.Marshal(map[string]any{"request_id": input.RequestID, "status": "assigned", "matches": matches, "proposals": proposals})
	case "topic_consolidation_v1":
		return []byte(`{"equivalent":false}`), nil
	case "community_placement_v1":
		return []byte(`{"parent_id":""}`), nil
	case assessment.EquivalenceSchemaName:
		var input assessment.Request
		if err := json.Unmarshal(content, &input); err != nil {
			return nil, err
		}
		return json.Marshal(runnerOrganizationResponse(input))
	default:
		return nil, fmt.Errorf("unexpected runner fixture provider schema %q", schema)
	}
}

func runnerOrganizationResponse(request assessment.Request) assessment.Response {
	response := assessment.Response{RequestID: request.RequestID, Definitions: []assessment.Definition{}, Items: []assessment.Decision{}, Equivalence: []assessment.Equivalence{}}
	created := map[string]string{}
	for _, item := range request.Items {
		if request.EquivalenceOnly || item.LockedDefinitionRef != "" {
			continue
		}
		kind, key := topic.Topic, "runner-storage"
		ref := item.PreferredDefinitionRef
		if ref == "" {
			for _, definition := range request.Definitions {
				if definition.Kind == kind {
					ref = definition.Ref
					break
				}
			}
		}
		if ref == "" {
			ref = created[key]
			if ref == "" {
				ref = "new-" + key
				created[key] = ref
				response.Definitions = append(response.Definitions, assessment.Definition{Ref: ref, Kind: kind, Key: key, Label: key, Description: "Runner fixture classification", Aliases: []string{}})
			}
		}
		response.Items = append(response.Items, assessment.Decision{Ref: item.Ref, Status: "classified", DefinitionRef: ref})
	}
	for _, pair := range request.Pairs {
		if pair.RequiredRelation == "" {
			response.Equivalence = append(response.Equivalence, assessment.Equivalence{Ref: pair.Ref, Relation: "distinct"})
		}
	}
	return response
}

func (f *runnerServiceFixture) snapshot(t *testing.T) evalharness.NativeObservation {
	t.Helper()
	snapshot, err := f.native.Snapshot(context.Background())
	require.NoError(t, err)
	return snapshot
}
