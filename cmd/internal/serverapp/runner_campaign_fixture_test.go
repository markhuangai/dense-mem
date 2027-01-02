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

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/assessor"
	auditapp "github.com/markhuangai/dense-mem/internal/audit"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	equivalencepg "github.com/markhuangai/dense-mem/internal/equivalence/postgres"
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
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	assessmentfixture "github.com/markhuangai/dense-mem/internal/testfixture/assessment"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type runnerServiceFixture struct {
	admin          *gorm.DB
	native         *evalharness.Native
	manifest       evalharness.Manifest
	mcp            *httptest.Server
	control        *httptest.Server
	provider       *runnerRememberAssessor
	reconciliation searchapp.SearchReconciliationService
}

func newRunnerServiceFixture(t *testing.T) *runnerServiceFixture {
	t.Helper()
	return newRunnerServiceFixtureAtMigration(t, "")
}

func newRunnerServiceFixtureAtMigration(t *testing.T, step string) *runnerServiceFixture {
	t.Helper()
	return runnerFixtureWithDecision(t, step, true, nil)
}

type runnerRecallTraffic struct {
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

func runnerFixtureWithDecision(t *testing.T, step string, configured bool, traffic *runnerRecallTraffic) *runnerServiceFixture {
	t.Helper()
	admin, app, rls, cleanup := setupRememberProcessorIntegrationDBAtMigration(t, step)
	t.Cleanup(cleanup)
	ctx := context.Background()
	teamID, ownerID := uuid.New(), uuid.New()
	require.NoError(t, accesspg.NewTeamRepository(admin, rls).Create(ctx, &domain.Team{ID: teamID, Name: "runner-" + uuid.NewString()}))
	credential := &domain.Credential{ID: ownerID, TeamID: teamID, Name: "runner owner", KeyHash: "synthetic", KeyPrefix: strings.ReplaceAll(ownerID.String(), "-", "")[:24], KeySuffix: "owner", Scopes: []string{"read", "write"}}
	if step == "" {
		require.NoError(t, accesspg.NewCredentialRepository(admin, rls, nil).CreateCredential(ctx, credential))
	} else {
		require.NoError(t, testfixture.CreateLegacyCredential(ctx, admin, rls, credential))
	}
	model, dimensions := ensureRememberProcessorIntegrationSearchContract(t, admin, rls)
	store := knowledgepg.NewStore(app, rls)
	provider := &runnerRememberAssessor{failures: 1}
	embedder := rememberProcessorIntegrationSearchEmbedder{model: model, dimensions: dimensions}
	writer := remember.NewService(remember.Dependencies{Synchronous: remember.NewSynchronousProcessor(remember.ProcessorDependencies{Ledger: store, Assessor: provider, EmbeddingExecutor: semanticwrite.NewProviderExecutor(embedder), Limits: assessor.DefaultSemanticAssessmentLimits()})})
	actorCtx := requestctx.WithActor(ctx, requestctx.Actor{TeamID: teamID, OwnerID: credential.OwnerID, IdentityID: credential.ActorIdentityID, MembershipID: credential.MembershipID, CredentialID: &credential.ID, KeyRevision: credential.KeyRevision, ReadRevision: credential.ReadRevision, AuthMethod: "api_key", Role: credential.Role, Grants: credential.Scopes, AllowedSpaces: credential.MemorySpaces()})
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
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		pause, key := "UPDATE equivalence_maintenance_state SET paused=true WHERE singleton", "EQUIVALENCE_MAINTENANCE_ENABLED"
		if step == "seed" {
			// This fixture exports a historical database before the V3 migration.
			pause, key = "UPDATE topic_maintenance_state SET paused=true WHERE singleton", "TOPIC_MAINTENANCE_ENABLED"
		}
		if err := tx.Exec(pause).Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO app_config(key,value) VALUES (?, 'false') ON CONFLICT(key) DO UPDATE SET value='false'", key).Error
	}))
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
		http.Error(w, "unexpected provider request", http.StatusBadRequest)
	}))
	t.Cleanup(upstream.Close)
	transport := structured.NewOpenAI(&config.Config{AIVerifierAPIURL: upstream.URL, AIVerifierAPIKey: "synthetic", AIVerifierModel: "runner-fixture"}, upstream.Client())
	limits := assessor.DefaultSemanticAssessmentLimits()
	equivalenceStore := equivalencepg.NewStore(app, rls)
	recallStore := recallpg.NewStore(app, rls, search, recallpg.LoadRecallEvidenceConflictRecords).
		WithOrganizationReader(func() recallpg.OrganizationReader { return equivalenceStore.NewRecallReader() })
	deps := recall.RecallDependencies{Search: recallStore, Provider: embedder, EquivalenceMaintenanceConfig: configuration}
	if traffic != nil {
		deps.DecisionSettings = configuration
		deps.Hop = recallHopConfig(config.Config{AIVerifierModel: "runner-fixture"}, transport, limits, nil, configuration.RecallMultiHopEnabled)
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
	control := runnerControlServer(t, configuration, searchapp.NewSearchConvergenceService(search, search))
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
	manifest := evalharness.Manifest{ImportWorkers: 10, Model: "runner-fixture", ContextWindowTokens: 300000, EmbeddingModel: model, EmbeddingDimensions: dimensions}
	return &runnerServiceFixture{admin: admin, native: native, manifest: manifest, mcp: mcp, control: control,
		provider: provider, reconciliation: searchapp.NewSearchReconciliationService(searchapp.SearchReconciliationDependencies{Repository: search, Projection: store, Executor: semanticwrite.NewProviderExecutor(embedder)})}
}

func runnerControlServer(t *testing.T, configuration *settings.AppConfigServiceImpl, convergence searchapp.SearchConvergenceReader) *httptest.Server {
	t.Helper()
	bindings := densehttp.ControlPortalServices{
		Config: configuration, Decisions: configuration, Convergence: convergence,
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

func (f *runnerServiceFixture) snapshot(t *testing.T) evalharness.NativeObservation {
	t.Helper()
	snapshot, err := f.native.Snapshot(context.Background())
	require.NoError(t, err)
	return snapshot
}
