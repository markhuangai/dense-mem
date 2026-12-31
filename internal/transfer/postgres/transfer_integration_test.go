//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	auditcontract "github.com/markhuangai/dense-mem/internal/audit/contract"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	privacypg "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	maintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpg "github.com/markhuangai/dense-mem/internal/search/postgres"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspg "github.com/markhuangai/dense-mem/internal/settings/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	topics "github.com/markhuangai/dense-mem/internal/topics/postgres"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	pgdriver "gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type transferDatabaseFixture struct {
	Admin, App *gorm.DB
	RLS        *storage.RLS
	Store      *store
	Knowledge  *knowledge.Store
	Search     *searchpg.Store
	Settings   *settings.AppConfigServiceImpl
	Provider   *transferFixtureProvider
	Authority  *access.ControlIdentityService
	Actor      transfer.Actor
	Service    *transfer.Service
	Config     func(context.Context) (transfer.RebuildConfiguration, error)
}

type transferFixtureProvider struct {
	calls      atomic.Int64
	model      string
	dimensions int
	endpoint   string
	axis       int
}

func (p *transferFixtureProvider) EmbedBatch(_ context.Context, texts []string) ([][]float32, string, error) {
	p.calls.Add(1)
	result := make([][]float32, len(texts))
	for index := range result {
		result[index] = make([]float32, p.dimensions)
		result[index][p.axis] = 1
	}
	return result, p.model, nil
}
func (p *transferFixtureProvider) Embed(ctx context.Context, text string) ([]float32, string, error) {
	vectors, model, err := p.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, model, err
	}
	return vectors[0], model, nil
}
func (p *transferFixtureProvider) ModelName() string { return p.model }
func (p *transferFixtureProvider) Dimensions() int   { return p.dimensions }
func (p *transferFixtureProvider) IsAvailable() bool { return true }

type transferFixturePeer struct {
	source *transfer.Service
	calls  atomic.Int64
}

func (p *transferFixturePeer) Exchange(ctx context.Context, _ string, wire transfer.WireRequest) (*transfer.WireReply, time.Duration, error) {
	p.calls.Add(1)
	reply, err := p.source.HandlePeer(ctx, wire)
	return reply, 0, err
}

func newTransferDatabase(t *testing.T) *transferDatabaseFixture {
	t.Helper()
	return newTransferDatabaseWithSearch(t, "transfer-fixture-model", 3)
}

func newTransferDatabaseWithSearch(t *testing.T, model string, dimensions int) *transferDatabaseFixture {
	t.Helper()
	return newTransferDatabaseWithInstaller(t, model, dimensions, storage.RunUp)
}

func newTransferDatabaseWithInstaller(t *testing.T, model string, dimensions int, install func(context.Context, *gorm.DB) error) *transferDatabaseFixture {
	t.Helper()
	if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		t.Skip("requires the registered disposable PostgreSQL precheck route")
	}
	ctx := t.Context()
	alias := "transfer-postgres-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	options := []testcontainers.ContainerCustomizer{tcpostgres.WithDatabase("transfer_test"), tcpostgres.WithUsername("transfer_admin"), tcpostgres.WithPassword("transfer_fixture_password"), testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute))}
	network := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK"))
	if network != "" {
		options = append(options, tcnetwork.WithNetworkName([]string{alias}, network))
	}
	container, err := testfixture.Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie", options...)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		require.NoError(t, container.Terminate(cleanup))
	})
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	if network != "" {
		parsed := &url.URL{Scheme: "postgres", User: url.UserPassword("transfer_admin", "transfer_fixture_password"), Host: alias + ":5432", Path: "/transfer_test", RawQuery: "sslmode=disable"}
		dsn = parsed.String()
	}
	admin, err := gorm.Open(pgdriver.Open(dsn), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	require.NoError(t, err)
	require.NoError(t, install(ctx, admin))
	role := "transfer_app_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	require.NoError(t, admin.Exec("CREATE ROLE "+role+" LOGIN PASSWORD 'transfer_app_fixture_password' NOSUPERUSER NOBYPASSRLS").Error)
	require.NoError(t, admin.Exec("GRANT USAGE ON SCHEMA public TO "+role).Error)
	require.NoError(t, admin.Exec("GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO "+role).Error)
	require.NoError(t, admin.Exec("ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT,INSERT,UPDATE,DELETE ON TABLES TO "+role).Error)
	require.NoError(t, admin.Exec("GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA public TO "+role).Error)
	require.NoError(t, admin.Exec("GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(UUID,UUID),dense_mem_lock_memory_space(UUID,UUID) TO "+role).Error)
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	parsed.User = url.UserPassword(role, "transfer_app_fixture_password")
	logger := observability.NewWithProtector(slog.LevelWarn, observability.NewCredentialProtector("control-transfer-fixture", "transfer_app_fixture_password"))
	app, err := storage.OpenWithLogger(ctx, &config.Config{PostgresDSN: parsed.String()}, logger)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, db := range []*gorm.DB{app, admin} {
			sqlDB, err := db.DB()
			require.NoError(t, err)
			require.NoError(t, sqlDB.Close())
		}
	})
	rls := storage.NewRLS()
	searchOwner := searchpg.NewStore(app, rls)
	active, err := searchpg.NewStore(admin, rls).EnsureActiveSearchContract(ctx, maintenance.EnsureActiveSearchContractInput{Provider: "openai", Model: model, Dimensions: dimensions})
	require.NoError(t, err)
	require.NotNil(t, active.Contract)
	provider := &transferFixtureProvider{model: active.Contract.EmbeddingModel, dimensions: active.Contract.EmbeddingDimensions, endpoint: "https://embeddings.transfer.test"}
	teamSettings := settings.NewAppConfigService(settingspg.NewAppConfigRepository(app, rls), nil)
	repository := NewStore(app, rls).WithAccessOwner(accesspg.NewSSORepository(app, rls)).WithTeamSettings(teamSettings)
	knowledgeOwner := knowledge.NewStore(app, rls)
	repository.WithSearchOwners(knowledgeOwner, topics.NewStore(app, rls))
	configuration := func(callCtx context.Context) (transfer.RebuildConfiguration, error) {
		current, err := searchOwner.GetActiveSearchContract(callCtx)
		if err != nil {
			return transfer.RebuildConfiguration{}, err
		}
		contract := transfer.SearchContract{Provider: current.EmbeddingProvider, Model: current.EmbeddingModel, Dimensions: current.EmbeddingDimensions, Metric: current.DistanceMetric, Normalization: current.VectorNormalization, DocumentVersion: fmt.Sprint(current.DocumentFormatVersion), QueryVersion: fmt.Sprint(current.QueryFormatVersion), DeploymentFingerprint: transfer.Digest([]byte("dense-mem.transfer.embedding-endpoint.v1:" + provider.endpoint))}
		raw, err := json.Marshal(contract)
		if err != nil {
			return transfer.RebuildConfiguration{}, err
		}
		contract.Fingerprint = transfer.Digest(raw)
		return transfer.RebuildConfiguration{ActiveContract: *current, Contract: contract, ProviderFingerprint: transfer.Digest([]byte(provider.endpoint + ":" + provider.model)), Timeout: 5 * time.Second, Fence: semanticwrite.Fence{Model: current.EmbeddingModel, Dimensions: current.EmbeddingDimensions, EmbeddingContractID: current.EmbeddingContractID, SearchGenerationID: current.SearchIndexGenerationID, SearchGenerationVersion: int64(current.IndexGeneration)}}, nil
	}
	repository.WithRebuildConfiguration(configuration)
	authority := access.NewControlIdentityService(accesspg.NewControlIdentityRepository(app, rls), accesspg.NewSSORepository(app, rls), access.ControlIdentityConfig{ControlToken: "control-transfer-fixture"})
	session, err := authority.CreateTokenSession(ctx, "control-transfer-fixture")
	require.NoError(t, err)
	actor, err := authority.ControlTransferActor(ctx, session.SessionToken, session.CSRFToken)
	require.NoError(t, err)
	service := transfer.NewService(repository, nil, authority, transfer.NewSearchRebuilder(repository, semanticwrite.NewProviderExecutor(provider), configuration, logger), logger)
	return &transferDatabaseFixture{Admin: admin, App: app, RLS: rls, Store: repository, Knowledge: knowledgeOwner, Search: searchOwner, Settings: teamSettings, Provider: provider, Authority: authority, Actor: *actor, Service: service, Config: configuration}
}

func transferFixtureVerifier(t *testing.T) string {
	t.Helper()
	hash, err := crypto.HashKey("synthetic-transfer-fixture-credential")
	require.NoError(t, err)
	return hash
}

func (f *transferDatabaseFixture) team(t *testing.T, name string) (uuid.UUID, *domain.Credential) {
	t.Helper()
	team, key, _ := f.teamWithCredential(t, name)
	return team, key
}

func (f *transferDatabaseFixture) legacyTeam(t *testing.T, name string) (uuid.UUID, *domain.Credential) {
	t.Helper()
	key, _ := f.teamKeyFixture(t, name)
	require.NoError(t, testfixture.CreateLegacyCredential(t.Context(), f.App, f.RLS, key))
	return key.TeamID, key
}

// Older sources queued retirements directly as erasure operations. Give the
// transfer inventory reader that historical projection only while building
// the handoff. The installer must always inspect the unmodified catalog.
func (f *transferDatabaseFixture) legacyRetirementView(t *testing.T) func() {
	t.Helper()
	require.NoError(t, f.Admin.Exec(`CREATE VIEW public.private_retirement_intents WITH (security_invoker=true) AS
 SELECT team_id FROM public.private_memory_erasure_operations
 WHERE retire_space AND status IN ('queued','processing')`).Error)
	return func() {
		t.Helper()
		require.NoError(t, f.Admin.Exec("DROP VIEW public.private_retirement_intents").Error)
	}
}

func (f *transferDatabaseFixture) teamKeyFixture(t *testing.T, name string) (*domain.Credential, string) {
	t.Helper()
	ctx := t.Context()
	id := uuid.New()
	require.NoError(t, accesspg.NewTeamRepository(f.App, f.RLS).Create(ctx, &domain.Team{ID: id, Name: name + "-" + uuid.NewString()}))
	raw, err := crypto.GenerateRawKey()
	require.NoError(t, err)
	hash, err := crypto.HashKey(raw)
	require.NoError(t, err)
	credential := &domain.Credential{ID: uuid.New(), TeamID: id, Name: "original credential", KeyHash: hash, KeyPrefix: crypto.GetKeyPrefix(raw), KeySuffix: crypto.GetKeySuffix(raw), Scopes: []string{"read", "write"}}
	return credential, raw
}

func (f *transferDatabaseFixture) teamWithCredential(t *testing.T, name string) (uuid.UUID, *domain.Credential, string) {
	t.Helper()
	ctx := t.Context()
	credential, raw := f.teamKeyFixture(t, name)
	hash := credential.KeyHash
	repo := accesspg.NewCredentialRepository(f.App, f.RLS, nil)
	require.NoError(t, repo.CreateCredential(ctx, credential))
	loaded, err := repo.GetActiveByPrefix(ctx, crypto.GetKeyPrefix(raw))
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Equal(t, credential.ID, loaded.ID)
	require.True(t, loaded.KeyPrefix == credential.KeyPrefix && loaded.KeyHash == hash)
	return credential.TeamID, loaded, raw
}

func (f *transferDatabaseFixture) remember(t *testing.T, key *domain.Credential, kind domain.MemorySpaceKind, text string) string {
	t.Helper()
	return f.rememberParts(t, key, kind, text, "")
}

func (f *transferDatabaseFixture) rememberParts(t *testing.T, key *domain.Credential, kind domain.MemorySpaceKind, text, tail string) string {
	t.Helper()
	owner := key.OwnerID.String()
	team := key.TeamID.String()
	space, generation := key.TeamSharedSpaceID.String(), key.TeamSharedSpaceGeneration
	if kind == domain.MemorySpacePrivate {
		space, generation = key.MemorySpaceID.String(), key.MemorySpaceGeneration
	}
	id, ingest, assessment := uuid.NewString(), uuid.NewString(), uuid.NewString()
	actor := requestctx.WithActor(t.Context(), requestctx.Actor{TeamID: key.TeamID, OwnerID: key.OwnerID, IdentityID: key.ActorIdentityID, MembershipID: key.MembershipID, CredentialID: &key.ID, KeyRevision: key.KeyRevision, ReadRevision: key.ReadRevision, AuthMethod: "api_key", Role: key.Role, Grants: key.Scopes, AllowedSpaces: key.MemorySpaces()})
	input := knowledge.SynchronousRememberCommitInput{TeamID: team, OwnerProfileID: owner, IngestID: ingest, SpaceID: space, SpaceGeneration: generation, IdempotencyKey: "transfer-" + uuid.NewString(), RequestHash: transfer.Digest([]byte(ingest)), SourceSummary: "transfer fixture", Metadata: map[string]any{"target_space": string(kind)}, Evidence: []knowledge.EvidenceInput{{FragmentID: id, Content: text, ContentHash: knowledgecontract.EvidenceContentHash(text), SourceType: "manual", Authority: "primary"}}, AssessmentID: assessment, AssessmentJSON: json.RawMessage(`{"request_id":"transfer-fixture"}`), ProviderTurns: 1, EvidenceSecurityResults: []knowledge.EvidenceSecurityResult{{FragmentID: id, EvidenceID: "evidence:0", EvidenceIndex: 0, Decision: "pass", Safe: true}}, Commit: knowledge.CommitSubmissionAssessmentInput{AssessmentID: assessment, Items: []knowledge.SubmissionAssessmentItemInput{{FragmentID: id}}, Payload: map[string]any{"response_hash": knowledgecontract.EvidenceContentHash(assessment), "model": "transfer-fixture-assessor", "tokenizer": "o200k_base", "candidate_context_tokens": 0, "candidate_context_truncated": false}}}
	sourceItem := uuid.NewString()
	input.SubmittedItems = []knowledgecontract.RememberSubmittedItem{{ID: sourceItem, Content: text, ContentHash: knowledgecontract.EvidenceContentHash(text), PolicyVersion: knowledgecontract.RememberPartitionPolicyVersion}}
	input.Evidence[0].Partition = &knowledgecontract.EvidencePartition{SourceItemID: sourceItem, End: len([]rune(text))}
	if tail != "" {
		source := &input.SubmittedItems[0]
		source.Content = text + tail
		source.ContentHash = knowledgecontract.EvidenceContentHash(source.Content)
		source.Heading = knowledgecontract.Heading{Kind: "title", Text: strings.TrimSuffix(text, "\n"), Model: "transfer-fixture-assessor"}
		second := input.Evidence[0]
		second.FragmentID = uuid.NewString()
		second.Content = tail
		second.ContentHash = knowledgecontract.EvidenceContentHash(tail)
		second.Partition = &knowledgecontract.EvidencePartition{SourceItemID: sourceItem, Index: 1, Start: len([]rune(text)), End: len([]rune(source.Content))}
		input.Evidence = append(input.Evidence, second)
		input.EvidenceSecurityResults = append(input.EvidenceSecurityResults, knowledge.EvidenceSecurityResult{FragmentID: second.FragmentID, EvidenceID: "evidence:1", EvidenceIndex: 1, Decision: "pass", Safe: true})
		input.Commit.Items = append(input.Commit.Items, knowledge.SubmissionAssessmentItemInput{FragmentID: second.FragmentID})
	}
	plan, err := f.Knowledge.PlanRememberEmbeddings(actor, input)
	require.NoError(t, err)
	results := make([]knowledge.InlineEmbeddingResult, len(plan.Documents))
	for index, document := range plan.Documents {
		vector := make([]float32, plan.EmbeddingDimensions)
		vector[0] = 1
		results[index] = knowledge.InlineEmbeddingResult{DocumentHash: document.DocumentHash, Embedding: vector, EmbeddingContractID: plan.EmbeddingContractID, EmbeddingDimensions: plan.EmbeddingDimensions, EmbeddingModel: plan.EmbeddingModel, SearchIndexGenerationID: plan.SearchIndexGenerationID, IndexGeneration: plan.IndexGeneration}
	}
	_, err = f.Knowledge.CommitRememberWithEmbeddings(actor, input, results)
	require.NoError(t, err)
	return id
}

func pairedTransfer(t *testing.T, a, b *transferDatabaseFixture, team uuid.UUID, additional ...uuid.UUID) (transfer.Choice, *transfer.Pairing) {
	t.Helper()
	peer := &transferFixturePeer{source: a.Service}
	logger := observability.NewWithProtector(slog.LevelWarn, observability.NewCredentialProtector("control-transfer-fixture"))
	b.Service = transfer.NewService(b.Store, peer, b.Authority, transfer.NewSearchRebuilder(b.Store, semanticwrite.NewProviderExecutor(b.Provider), b.Config, logger), logger)
	pairing, err := b.Service.Connect(t.Context(), b.Actor, "https://source.transfer.test/source-prefix")
	require.NoError(t, err)
	teams := append([]uuid.UUID{team}, additional...)
	_, err = a.Service.AllowPreview(t.Context(), a.Actor, pairing.Request, teams)
	require.NoError(t, err)
	check, err := b.Service.CheckHost(t.Context(), b.Actor, pairing.Request.ID)
	require.NoError(t, err)
	require.Empty(t, check.Choices)
	require.Equal(t, int64(1), peer.calls.Load())
	check, err = b.Service.PinSource(t.Context(), b.Actor, pairing.Request.ID, check.Identity)
	require.NoError(t, err)
	require.Equal(t, int64(2), peer.calls.Load())
	require.Len(t, check.Choices, len(teams))
	return check.Choices[0], pairing
}

func confirmTransfer(t *testing.T, a, b *transferDatabaseFixture, team uuid.UUID) *transfer.Job {
	t.Helper()
	choice, pairing := pairedTransfer(t, a, b, team)
	review, err := b.Service.Preview(t.Context(), b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "Incoming-" + uuid.NewString()})
	require.NoError(t, err)
	require.NotEqual(t, "blocked", review.Status)
	warnings := []string{}
	for _, finding := range review.Findings {
		if finding.Level == "warning" {
			warnings = append(warnings, finding.Code)
		}
	}
	confirmation := transfer.Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(), CompatibilityAccepted: true, ScopeAccepted: true, Warnings: warnings}
	job, err := b.Service.Confirm(t.Context(), b.Actor, confirmation)
	require.NoError(t, err)
	replay, err := b.Service.Confirm(t.Context(), b.Actor, confirmation)
	require.NoError(t, err)
	require.Equal(t, job.ID, replay.ID)
	return job
}

func startTransferWorker(t *testing.T, service *transfer.Service) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- service.Run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("transfer worker did not stop")
		}
	})
	t.Cleanup(stop)
	return stop
}

func waitTransferPhase(t *testing.T, f *transferDatabaseFixture, id uuid.UUID, phase transfer.Phase) *transfer.Job {
	t.Helper()
	var result *transfer.Job
	require.Eventually(t, func() bool {
		job, err := f.Store.GetJob(t.Context(), id)
		if err != nil {
			return false
		}
		result = job
		return job.Phase == phase
	}, 45*time.Second, 20*time.Millisecond)
	require.Equal(t, phase, result.Phase, result.LastReason)
	return result
}

func TestTeamTransferTwoHostPublication(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key, raw := a.teamWithCredential(t, "source-selected")
	other, otherKey := a.team(t, "source-unrelated")
	_, _ = b.team(t, "existing-destination")
	privateID := a.remember(t, key, domain.MemorySpacePrivate, "Exact private Unicode: 記憶 café 🚀")
	sharedID := a.remember(t, key, domain.MemorySpaceTeamShared, "Exact shared Evidence with immutable provenance.")
	sourceEvent := uuid.New()
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO audit_log(id,team_id,timestamp,operation,entity_type,entity_id,memory_space_id,before_payload,metadata) VALUES(?,?,now()-interval '40 days','remember','evidence',?,?,?::jsonb,?::jsonb)", sourceEvent, team, privateID, key.MemorySpaceID, `{"content":"historical-private-payload-canary"}`, `{"credential":"historical-auth-canary"}`).Error
	}))
	job := confirmTransfer(t, a, b, team)
	startTransferWorker(t, b.Service)
	waitTransferPhase(t, a, job.ID, transfer.AwaitingSource)
	paused, err := a.Service.Pause(t.Context(), a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	require.Equal(t, transfer.Snapshotting, paused.Phase)
	pausedTeam, err := accesspg.NewTeamRepository(a.App, a.RLS).GetByID(t.Context(), team)
	require.NoError(t, err)
	require.NotNil(t, pausedTeam)
	require.Equal(t, "archived", pausedTeam.Status)
	verifySourceAudit := func() {
		t.Helper()
		result, err := auditpg.NewStore(a.App, a.RLS).PruneAuditBatch(t.Context(), auditcontract.RetentionCursor{})
		require.NoError(t, err)
		require.Positive(t, result.Scanned)
		var kept bool
		require.NoError(t, a.Admin.Raw("SELECT EXISTS(SELECT FROM audit_log WHERE id=?)", sourceEvent).Row().Scan(&kept))
		require.True(t, kept)
	}
	verifySourceAudit()
	startTransferWorker(t, a.Service)
	ready := waitTransferPhase(t, b, job.ID, transfer.AwaitingHandoff)
	require.Nil(t, ready.RebuildReview)
	require.Zero(t, b.Provider.calls.Load())
	waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
	_, err = a.Service.Release(t.Context(), a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	completed := waitTransferPhase(t, b, job.ID, transfer.Completed)
	require.True(t, completed.Activated)
	waitTransferPhase(t, a, job.ID, transfer.Completed)
	verifySourceAudit()
	history, err := b.Service.History(t.Context(), b.Actor, job.ID, 100, 0)
	require.NoError(t, err)
	foundHistory := false
	for _, entry := range history {
		if entry.SourceEventID == sourceEvent {
			foundHistory = true
			require.Equal(t, privateID, entry.EntityID)
			require.Equal(t, key.MemorySpaceID, *entry.MemorySpaceID)
		}
	}
	require.True(t, foundHistory)
	historyJSON, err := json.Marshal(history)
	require.NoError(t, err)
	require.NotContains(t, string(historyJSON), "historical-private-payload-canary")
	require.NotContains(t, string(historyJSON), "historical-auth-canary")
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM audit_log WHERE id=?", sourceEvent).Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
	imported, err := accesspg.NewCredentialRepository(b.App, b.RLS, nil).GetActiveByPrefix(t.Context(), crypto.GetKeyPrefix(raw))
	require.NoError(t, err)
	require.NotNil(t, imported)
	require.Equal(t, team, imported.TeamID)
	require.Equal(t, key.ID, imported.ID)
	require.True(t, key.KeyHash == imported.KeyHash)
	require.True(t, crypto.VerifyKey(raw, imported.KeyHash))
	require.Equal(t, key.MemorySpaceID, imported.MemorySpaceID)
	require.Equal(t, key.Scopes, imported.Scopes)
	sourceKey, err := accesspg.NewCredentialRepository(a.App, a.RLS, nil).GetActiveByPrefix(t.Context(), crypto.GetKeyPrefix(raw))
	require.NoError(t, err)
	require.True(t, sourceKey == nil)
	unaffected, err := accesspg.NewCredentialRepository(a.App, a.RLS, nil).GetByIDForTeam(t.Context(), other, otherKey.ID)
	require.NoError(t, err)
	require.NotNil(t, unaffected)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM evidence_fragments WHERE team_id=? AND fragment_id IN (?::uuid,?::uuid)", team, privateID, sharedID).Row().Scan(&count); err != nil {
			return err
		}
		require.EqualValues(t, 2, count)
		return nil
	}))
	err = a.RLS.WithTeamTx(t.Context(), a.App, team.String(), func(tx *gorm.DB) error { return tx.Exec("UPDATE teams SET status='active' WHERE id=?", team).Error })
	require.Error(t, err)
}

func TestTeamTransferPreviewConsentAndStaleInventory(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "review-source")
	_, _ = a.team(t, "hidden-source")
	before, err := a.Store.InspectSource(t.Context(), team, "")
	require.NoError(t, err)
	choice, pairing := pairedTransfer(t, a, b, team)
	for range 2 {
		review, err := b.Service.Preview(t.Context(), b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "Reviewed destination"})
		require.NoError(t, err)
		require.NotNil(t, review)
	}
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		for _, name := range []string{"team_transfer_jobs", "team_transfer_parts", "team_transfer_fragments", "team_transfer_fences"} {
			var count int64
			if err := tx.Raw("SELECT count(*) FROM " + name).Row().Scan(&count); err != nil {
				return err
			}
			require.Zero(t, count, name)
		}
		return nil
	}))
	require.Zero(t, b.Provider.calls.Load())
	after, err := a.Store.InspectSource(t.Context(), team, "")
	require.NoError(t, err)
	require.Equal(t, before.Fingerprint, after.Fingerprint)
	review, err := b.Service.Preview(t.Context(), b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "Reviewed destination"})
	require.NoError(t, err)
	confirm := transfer.Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(), CompatibilityAccepted: true, ScopeAccepted: false, Warnings: []string{}}
	_, err = b.Service.Confirm(t.Context(), b.Actor, confirm)
	require.ErrorIs(t, err, transfer.ErrDenied)
	_, err = accesspg.NewCredentialRepository(a.App, a.RLS, nil).RevokeForTeam(t.Context(), team, key.ID)
	require.NoError(t, err)
	confirm.ScopeAccepted = true
	_, err = b.Service.Confirm(t.Context(), b.Actor, confirm)
	require.ErrorIs(t, err, transfer.ErrStale)
	_, err = b.Service.Resume(t.Context(), b.Actor, review.ID)
	require.Error(t, err)
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		var status string
		if err := tx.Raw("SELECT status FROM teams WHERE id=?", team).Row().Scan(&status); err != nil {
			return err
		}
		require.Equal(t, "active", status)
		return nil
	}))
}

func TestTeamTransferLeasesPartsReservationsAndPauseGuard(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "fenced-source")
	other, _ := a.team(t, "unrelated-source")
	destinationTeam, _ := b.team(t, "unrelated-destination")
	for index := range 64 {
		a.remember(t, key, domain.MemorySpacePrivate, fmt.Sprintf("Framed source row %d: %s", index, strings.Repeat("Large exact private source 記憶. ", 300)))
	}
	job := confirmTransfer(t, a, b, team)
	rollback := errors.New("fixture transaction rollback")
	require.ErrorIs(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		current, err := jobTx(tx, job.ID, true)
		if err != nil {
			return err
		}
		current.Phase = transfer.Attention
		if err := saveJobTx(tx, *current); err != nil {
			return err
		}
		return rollback
	}), rollback)
	unchanged, err := b.Store.GetJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.AwaitingSource, unchanged.Phase)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM audit_log WHERE entity_id=? AND operation='transfer_phase_changed'", job.ID.String()).Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
	sourcePairing, err := a.Store.GetPairing(t.Context(), job.PairingID)
	require.NoError(t, err)
	_, err = a.Store.ReceiveConfirmation(t.Context(), *sourcePairing, transfer.PeerJob(*job))
	require.NoError(t, err)
	_, err = a.Service.Pause(t.Context(), a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	err = a.RLS.WithTeamTx(t.Context(), a.App, team.String(), func(tx *gorm.DB) error {
		return tx.Exec("UPDATE teams SET description='must stay blocked' WHERE id=?", team).Error
	})
	require.Error(t, err)
	require.NoError(t, a.RLS.WithTeamTx(t.Context(), a.App, other.String(), func(tx *gorm.DB) error {
		return tx.Exec("UPDATE teams SET description='unrelated team remains usable' WHERE id=?", other).Error
	}))
	reserved := &domain.Credential{ID: uuid.New(), TeamID: destinationTeam, Name: "lookup collision", KeyHash: transferFixtureVerifier(t), KeyPrefix: key.KeyPrefix, Scopes: []string{"read"}}
	require.Error(t, accesspg.NewCredentialRepository(b.App, b.RLS, nil).CreateCredential(t.Context(), reserved))
	distinct := &domain.Credential{ID: uuid.New(), TeamID: destinationTeam, Name: "different current lookup", KeyHash: transferFixtureVerifier(t), KeyPrefix: key.KeyPrefix[:12] + strings.Repeat("f", 12), Scopes: []string{"read"}}
	if distinct.KeyPrefix == key.KeyPrefix {
		distinct.KeyPrefix = key.KeyPrefix[:12] + strings.Repeat("e", 12)
	}
	require.NoError(t, accesspg.NewCredentialRepository(b.App, b.RLS, nil).CreateCredential(t.Context(), distinct))
	first, err := a.Store.Claim(t.Context(), "old-source-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, first)
	snapshotID := uuid.New()
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		if _, err := checkLeaseTx(tx, *first); err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO team_transfer_snapshot_cursors(job_id,snapshot_id) VALUES(?,?)", job.ID, snapshotID).Error; err != nil {
			return err
		}
		cursor, err := readSnapshotCursor(tx, job.ID)
		if err != nil {
			return err
		}
		require.Equal(t, snapshotID, cursor.SnapshotID)
		require.JSONEq(t, `[]`, string(cursor.Key))
		require.Nil(t, cursor.RecordKey)
		return nil
	}))
	require.NoError(t, a.Store.BuildSnapshotBatch(t.Context(), *first))
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE id=?", job.ID).Error
	}))
	next, err := a.Store.Claim(t.Context(), "replacement-source-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Greater(t, next.LeaseGeneration, first.LeaseGeneration)
	require.ErrorIs(t, a.Store.BuildSnapshotBatch(t.Context(), *first), transfer.ErrLeaseLost)
	var source *transfer.Job
	for turn := 0; turn < 500; turn++ {
		source, err = a.Store.GetJob(t.Context(), job.ID)
		require.NoError(t, err)
		if source.Phase != transfer.Snapshotting {
			break
		}
		require.NoError(t, a.Store.BuildSnapshotBatch(t.Context(), *next))
	}
	require.Equal(t, transfer.Downloading, source.Phase)
	require.NotNil(t, source.Manifest)
	require.Equal(t, snapshotID, source.Manifest.SnapshotID)
	require.Greater(t, source.Manifest.Bytes, int64(1<<20))
	require.Greater(t, len(source.Manifest.Parts), 1)
	bClaim, err := b.Store.Claim(t.Context(), "destination-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, bClaim)
	require.NoError(t, b.Store.SavePeerState(t.Context(), *bClaim, *source))
	require.NoError(t, b.Store.FinishAttempt(t.Context(), *bClaim, nil, "", false))
	bClaim, err = b.Store.Claim(t.Context(), "destination-worker", time.Minute)
	require.NoError(t, err)
	require.Equal(t, transfer.Downloading, bClaim.Phase)
	part, err := a.Store.ReadPart(t.Context(), job.ID, source.Manifest.SnapshotID, 0)
	require.NoError(t, err)
	altered := *part
	altered.Data = append([]byte(nil), part.Data...)
	altered.Data[len(altered.Data)-1] ^= 1
	require.ErrorIs(t, b.Store.SavePart(t.Context(), *bClaim, *source.Manifest, altered), transfer.ErrIntegrity)
	require.NoError(t, b.Store.SavePart(t.Context(), *bClaim, *source.Manifest, *part))
	foundPrivate := false
	for _, span := range part.Spans {
		if span.SpaceID == key.MemorySpaceID {
			foundPrivate = true
			require.Equal(t, key.MembershipID, span.OwnerMembershipID)
		}
	}
	require.True(t, foundPrivate)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var owner uuid.UUID
		if err := tx.Raw("SELECT owner_membership_id FROM team_transfer_copies WHERE job_id=? AND space_id=? AND generation=?", job.ID, key.MemorySpaceID, key.MemorySpaceGeneration).Row().Scan(&owner); err != nil {
			return err
		}
		require.Equal(t, key.MembershipID, owner)
		return nil
	}))
	require.NoError(t, b.Store.FinishAttempt(t.Context(), *bClaim, nil, "", false))
	fresh, err := b.Store.Claim(t.Context(), "replacement-destination-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.NoError(t, b.Store.SavePart(t.Context(), *fresh, *source.Manifest, *part))
	require.ErrorIs(t, b.Store.SavePart(t.Context(), *bClaim, *source.Manifest, *part), transfer.ErrLeaseLost)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM team_transfer_parts WHERE job_id=?", job.ID).Row().Scan(&count); err != nil {
			return err
		}
		require.EqualValues(t, 1, count)
		if err := tx.Raw("SELECT count(*) FROM teams WHERE id=?", team).Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
	require.NoError(t, b.RLS.WithTeamTx(t.Context(), b.App, destinationTeam.String(), func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM team_transfer_fragments").Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
}

func TestTeamTransferIdentityRestartAndConcurrentConfirmation(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	first, err := a.Store.Identity(t.Context())
	require.NoError(t, err)
	encoded, err := json.Marshal(first.Public)
	require.NoError(t, err)
	restarted := NewStore(a.App, a.RLS)
	for range 5 {
		loaded, err := restarted.Identity(t.Context())
		require.NoError(t, err)
		again, err := json.Marshal(loaded.Public)
		require.NoError(t, err)
		require.Equal(t, string(encoded), string(again))
		require.NoError(t, transfer.ValidatePrivateIdentity(loaded))
	}
	team, _ := a.team(t, "confirmation-race")
	choice, pairing := pairedTransfer(t, a, b, team)
	review, err := b.Service.Preview(t.Context(), b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "Concurrent reviewed destination"})
	require.NoError(t, err)
	var saved transfer.Review
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var raw []byte
		if err := tx.Raw("SELECT body FROM team_transfer_reviews WHERE id=?", review.ID).Row().Scan(&raw); err != nil {
			return err
		}
		return json.Unmarshal(raw, &saved)
	}))
	version, err := transfer.ReviewVersion(saved)
	require.NoError(t, err)
	require.Equal(t, review.Version, version)
	session, err := b.Authority.CreateTokenSession(t.Context(), "control-transfer-fixture")
	require.NoError(t, err)
	another, err := b.Authority.ControlTransferActor(t.Context(), session.SessionToken, session.CSRFToken)
	require.NoError(t, err)
	confirmation := transfer.Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(), CompatibilityAccepted: true, ScopeAccepted: true, Warnings: []string{}}
	for _, finding := range review.Findings {
		if finding.Level == "warning" {
			confirmation.Warnings = append(confirmation.Warnings, finding.Code)
		}
	}
	_, err = b.Service.Confirm(t.Context(), *another, confirmation)
	require.ErrorIs(t, err, transfer.ErrDenied)
	results := make(chan *transfer.Job, 8)
	failures := make(chan error, 8)
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			job, err := b.Service.Confirm(t.Context(), b.Actor, confirmation)
			if err != nil {
				failures <- err
				return
			}
			results <- job
		}()
	}
	workers.Wait()
	close(results)
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	var jobID uuid.UUID
	for job := range results {
		if jobID == uuid.Nil {
			jobID = job.ID
		}
		require.Equal(t, jobID, job.ID)
	}
	require.NotEqual(t, uuid.Nil, jobID)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var jobs, receipts int64
		if err := tx.Raw("SELECT count(*) FROM team_transfer_jobs WHERE pairing_id=?", pairing.Request.ID).Row().Scan(&jobs); err != nil {
			return err
		}
		if err := tx.Raw("SELECT count(*) FROM team_transfer_start_receipts WHERE operation_id=?", confirmation.OperationID).Row().Scan(&receipts); err != nil {
			return err
		}
		require.EqualValues(t, 1, jobs)
		require.EqualValues(t, 1, receipts)
		return nil
	}))
}

func (f *transferDatabaseFixture) sso(t *testing.T, team uuid.UUID, subject string) (*domain.SSOProvider, *domain.SSOIdentity, *domain.SSOGroupMapping) {
	t.Helper()
	repository := accesspg.NewSSORepository(f.App, f.RLS)
	provider := &domain.SSOProvider{Name: "Transfer identity provider", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://transfer-issuer.example.test", ClientID: "transfer-client", IdentityClaim: "sub", GroupsScopes: []string{}, Enabled: true}
	require.NoError(t, repository.CreateProvider(t.Context(), provider))
	identity := &domain.SSOIdentity{ID: uuid.New(), ProviderID: provider.ID, Subject: subject, ExternalID: subject, DisplayName: "Transfer test human", Active: true}
	require.NoError(t, repository.UpsertIdentity(t.Context(), identity))
	mapping := &domain.SSOGroupMapping{ProviderID: provider.ID, TeamID: team, GroupID: "ResearchManagerPermission", GroupName: "Research managers", Scopes: []string{"read", "write"}, Role: "manager", Enabled: true}
	require.NoError(t, repository.CreateMapping(t.Context(), mapping))
	_, err := repository.UpsertTeamMembershipForMapping(t.Context(), *identity, *mapping, "Transfer test human")
	require.NoError(t, err)
	return provider, identity, mapping
}

func stageTransferManually(t *testing.T, a, b *transferDatabaseFixture, job *transfer.Job) *transfer.Job {
	t.Helper()
	ctx := t.Context()
	downloadTransferManually(t, a, b, job)
	claim, err := b.Store.Claim(ctx, "manual-preparation", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	_, err = b.Store.PrepareDestination(ctx, *claim)
	require.NoError(t, err)
	require.NoError(t, b.Store.FinishAttempt(ctx, *claim, nil, "", false))
	staged, err := b.Store.GetJob(ctx, job.ID)
	require.NoError(t, err)
	return staged
}

func beginTransferDownload(t *testing.T, a, b *transferDatabaseFixture, job *transfer.Job) *transfer.Job {
	t.Helper()
	ctx := t.Context()
	pairing, err := a.Store.GetPairing(ctx, job.PairingID)
	require.NoError(t, err)
	_, err = a.Store.ReceiveConfirmation(ctx, *pairing, transfer.PeerJob(*job))
	require.NoError(t, err)
	_, err = a.Service.Pause(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	sourceClaim, err := a.Store.Claim(ctx, "manual-source", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, sourceClaim)
	var source *transfer.Job
	for range 1000 {
		require.NoError(t, a.Store.BuildSnapshotBatch(ctx, *sourceClaim))
		source, err = a.Store.GetJob(ctx, job.ID)
		require.NoError(t, err)
		if source.Phase != transfer.Snapshotting {
			break
		}
	}
	require.Equal(t, transfer.Downloading, source.Phase)
	require.NoError(t, a.Store.FinishAttempt(ctx, *sourceClaim, nil, "", false))
	claim, err := b.Store.Claim(ctx, "manual-destination", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.NoError(t, b.Store.SavePeerState(ctx, *claim, *source))
	require.NoError(t, b.Store.FinishAttempt(ctx, *claim, nil, "", false))
	return source
}

func downloadTransferManually(t *testing.T, a, b *transferDatabaseFixture, job *transfer.Job) *transfer.Job {
	t.Helper()
	ctx := t.Context()
	source := beginTransferDownload(t, a, b, job)
	for range 1000 {
		claim, err := b.Store.Claim(ctx, "manual-destination", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		switch claim.Phase {
		case transfer.Downloading:
			part, err := a.Store.ReadPart(ctx, job.ID, source.Manifest.SnapshotID, claim.VerifiedParts)
			require.NoError(t, err)
			require.NoError(t, b.Store.SavePart(ctx, *claim, *source.Manifest, *part))
		case transfer.Validating:
			require.NoError(t, b.Store.ValidateStaging(ctx, *claim))
		case transfer.Preparing:
			require.NoError(t, b.Store.FinishAttempt(ctx, *claim, nil, "", false))
			staged, err := b.Store.GetJob(ctx, job.ID)
			require.NoError(t, err)
			return staged
		default:
			t.Fatalf("unexpected phase %s", claim.Phase)
		}
		require.NoError(t, b.Store.FinishAttempt(ctx, *claim, nil, "", false))
	}
	t.Fatal("transfer did not finish bounded staging work")
	return nil
}

func TestTeamTransferImportedAccessDenials(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, _ := a.team(t, "suspended-source")
	existing, _ := b.team(t, "existing-human-team")
	_, sourceIdentity, _ := a.sso(t, team, "same-verified-subject")
	destinationProvider, destinationIdentity, _ := b.sso(t, existing, "same-verified-subject")
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_memberships SET status='suspended' WHERE team_id=? AND actor_identity_id=?", team, sourceIdentity.ID).Error
	}))
	job := confirmTransfer(t, a, b, team)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_identity_mappings SET destination_id=? WHERE pairing_id=?", uuid.New(), job.PairingID).Error
	}))
	staged := stageTransferManually(t, a, b, job)
	require.Equal(t, transfer.Preparing, staged.Phase)
	identity, err := b.Store.Identity(t.Context())
	require.NoError(t, err)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		if err := b.Store.publishRowsTx(tx, identity, *staged); err != nil {
			return err
		}
		var denied bool
		var status string
		if err := tx.Raw("SELECT transfer_access_denied,status FROM team_memberships WHERE team_id=? AND actor_identity_id=?", team, destinationIdentity.ID).Row().Scan(&denied, &status); err != nil {
			return err
		}
		require.True(t, denied)
		require.Equal(t, "suspended", status)
		return tx.Exec("UPDATE team_transfer_fences SET state='active' WHERE job_id=?", job.ID).Error
	}))
	importedMapping := domain.SSOGroupMapping{ProviderID: destinationProvider.ID, TeamID: team, GroupID: "ResearchManagerPermission", Scopes: []string{"read", "write"}, Role: "manager", Enabled: true}
	repository := accesspg.NewSSORepository(b.App, b.RLS)
	_, err = repository.UpsertTeamMembershipForMapping(t.Context(), *destinationIdentity, importedMapping, "Fresh login")
	require.ErrorIs(t, err, accesscontract.ErrImportedMembershipDenied)
	memberships, err := repository.ListTeamMembershipsForIdentity(t.Context(), destinationIdentity.ID)
	require.NoError(t, err)
	require.Len(t, memberships, 1)
	require.Equal(t, existing, memberships[0].Team.ID)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var active, denied bool
		if err := tx.Raw("SELECT actor.active,membership.transfer_access_denied FROM actor_identities actor JOIN team_memberships membership ON membership.actor_identity_id=actor.id WHERE membership.team_id=? AND actor.id=?", existing, destinationIdentity.ID).Row().Scan(&active, &denied); err != nil {
			return err
		}
		require.True(t, active)
		require.False(t, denied)
		return nil
	}))
}

func TestTeamTransferDirectoryAndOAuthCompatibility(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, _ := a.team(t, "directory-source")
	existing, _ := b.team(t, "Research")
	_, _, _ = a.sso(t, team, "same-directory-person")
	provider, _, mapping := b.sso(t, existing, "same-directory-person")
	directory := accesspg.NewDirectoryIdentityRepository(b.App, b.RLS)
	connector := &domain.DirectoryConnector{ProviderID: provider.ID, Status: domain.DirectoryConnectorActive, GroupPattern: "^(?P<team>.+?)(?P<role>ManagerPermission)$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{"ManagerPermission": {Role: "manager", Scopes: []string{"read", "write"}}}, MaxAutoTeams: 5, CredentialVersion: 1}
	require.NoError(t, directory.CreateDirectoryConnector(t.Context(), connector))
	group, err := directory.UpsertDirectoryGroup(t.Context(), domain.DirectoryGroup{ConnectorID: connector.ID, ExternalID: mapping.GroupID, DisplayName: "ResearchManagerPermission", Active: true})
	require.NoError(t, err)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE sso_group_mappings SET origin='directory' WHERE id=?", mapping.ID).Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO sso_directory_group_bindings(connector_id,group_id,team_id,origin,scopes,role) VALUES(?,?,?,'exact_name',ARRAY['read','write'],'manager')", connector.ID, group.ID, existing).Error
	}))
	choice, pairing := pairedTransfer(t, a, b, team)
	review, err := b.Service.Preview(t.Context(), b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "Renamed imported Research"})
	require.NoError(t, err)
	require.Equal(t, "blocked", review.Status)
	found := false
	for _, finding := range review.Findings {
		if finding.Code == "directory_mapping_conflict" {
			found = true
		}
	}
	require.True(t, found)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE sso_group_mappings SET origin='manual' WHERE id=?", mapping.ID).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE sso_directory_connectors SET status='disabled' WHERE id=?", connector.ID).Error
	}))
	review, err = b.Service.Preview(t.Context(), b.Actor, pairing.Request.ID, transfer.Selection{Choice: choice.Reference, DestinationName: "Renamed imported Research"})
	require.NoError(t, err)
	// A second team is valid. Consent selects a membership explicitly.
	require.NotEqual(t, "blocked", review.Status, review.Findings)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM team_transfer_jobs").Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		var current uuid.UUID
		if err := tx.Raw("SELECT team_id FROM sso_directory_group_bindings WHERE connector_id=? AND group_id=?", connector.ID, group.ID).Row().Scan(&current); err != nil {
			return err
		}
		require.Equal(t, existing, current)
		return nil
	}))
}

func TestTeamTransferRebuildRestartAndChangedContract(t *testing.T) {
	testRebuildRestartAndChangedContract(t, false)
}
func testRebuildRestartAndChangedContract(t *testing.T, heading bool) {
	t.Helper()
	a, b := newTransferDatabase(t), newTransferDatabaseWithSearch(t, "transfer-second-model", 3)
	team, key := a.team(t, "rebuild-source")
	ordinary := 10
	if heading {
		a.rememberParts(t, key, domain.MemorySpacePrivate, "Atlas\n", "Storage moved.")
		ordinary -= 3 // Two ordinary documents plus one heading vector.
	}
	for index := range ordinary {
		a.remember(t, key, domain.MemorySpacePrivate, fmt.Sprintf("Exact document %d retained through approved rebuild", index))
	}
	job := confirmTransfer(t, a, b, team)
	staged := stageTransferManually(t, a, b, job)
	require.Equal(t, transfer.AwaitingRebuild, staged.Phase)
	require.NotNil(t, staged.RebuildReview)
	require.EqualValues(t, 10, staged.RebuildReview.PrivateDocuments)
	require.Zero(t, b.Provider.calls.Load())
	_, err := b.Service.Rebuild(t.Context(), b.Actor, job.ID, staged.RebuildReview.Version)
	require.NoError(t, err)
	claim, err := b.Store.Claim(t.Context(), "lost-provider-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	config, err := b.Config(t.Context())
	require.NoError(t, err)
	batch, err := b.Store.BeginRebuildBatch(t.Context(), *claim, config)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE id=?", job.ID).Error
	}))
	recovered, err := b.Store.Claim(t.Context(), "restarted-provider-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, recovered)
	_, err = b.Store.BeginRebuildBatch(t.Context(), *recovered, config)
	require.ErrorIs(t, err, transfer.ErrProviderOutcomeUnknown)
	require.NoError(t, b.Store.FinishAttempt(t.Context(), *recovered, nil, "provider_outcome_unknown", false))
	current, err := b.Store.GetJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "provider_outcome_unknown", current.LastReason)
	require.Equal(t, 1, current.RebuildReview.UnknownBatches)
	require.Zero(t, b.Provider.calls.Load())
	refreshed, err := b.Service.RefreshRebuildReview(t.Context(), b.Actor, job.ID)
	require.NoError(t, err)
	_, err = b.Service.Rebuild(t.Context(), b.Actor, job.ID, refreshed.RebuildReview.Version)
	require.NoError(t, err)
	claim, err = b.Store.Claim(t.Context(), "approved-provider-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	batch, err = b.Store.BeginRebuildBatch(t.Context(), *claim, config)
	require.NoError(t, err)
	require.Len(t, batch.Plan.Documents, 8)
	result, err := semanticwrite.NewProviderExecutor(b.Provider).Execute(t.Context(), batch.Plan)
	require.NoError(t, err)
	require.NoError(t, b.Store.CompleteRebuildBatch(t.Context(), *claim, *batch, result))
	require.EqualValues(t, 1, b.Provider.calls.Load())
	require.NoError(t, b.Store.FinishAttempt(t.Context(), *claim, nil, "review_changed", false))
	b.Provider.endpoint = "https://replacement-embeddings.transfer.test"
	refreshed, err = b.Service.RefreshRebuildReview(t.Context(), b.Actor, job.ID)
	require.NoError(t, err)
	require.EqualValues(t, 8, refreshed.RebuildReview.CompletedResultsToRebuild)
	require.EqualValues(t, 10, refreshed.RebuildReview.PrivateDocuments)
	require.True(t, refreshed.RebuildReview.ContractChanged)
	_, err = b.Service.Rebuild(t.Context(), b.Actor, job.ID, staged.RebuildReview.Version)
	require.Error(t, err)
	require.EqualValues(t, 1, b.Provider.calls.Load())
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var archived int64
		if err := tx.Raw("SELECT count(*) FROM team_transfer_rebuild_history WHERE job_id=? AND vector_ciphertext<>''", job.ID).Row().Scan(&archived); err != nil {
			return err
		}
		require.EqualValues(t, 8, archived)
		return nil
	}))
	_, err = b.Service.Rebuild(t.Context(), b.Actor, job.ID, refreshed.RebuildReview.Version)
	require.NoError(t, err)
	config, err = b.Config(t.Context())
	require.NoError(t, err)
	for range 3 {
		claim, err = b.Store.Claim(t.Context(), "new-contract-worker", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		batch, err = b.Store.BeginRebuildBatch(t.Context(), *claim, config)
		require.NoError(t, err)
		if batch == nil {
			require.NoError(t, b.Store.FinishRebuild(t.Context(), *claim))
			require.NoError(t, b.Store.FinishAttempt(t.Context(), *claim, nil, "", false))
			break
		}
		result, err = semanticwrite.NewProviderExecutor(b.Provider).Execute(t.Context(), batch.Plan)
		require.NoError(t, err)
		require.NoError(t, b.Store.CompleteRebuildBatch(t.Context(), *claim, *batch, result))
		require.NoError(t, b.Store.FinishAttempt(t.Context(), *claim, nil, "", false))
	}
	require.EqualValues(t, 3, b.Provider.calls.Load())
	claim, err = b.Store.Claim(t.Context(), "final-preparation", time.Minute)
	require.NoError(t, err)
	require.Equal(t, transfer.Preparing, claim.Phase)
	fingerprint, err := b.Store.PrepareDestination(t.Context(), *claim)
	require.NoError(t, err)
	require.NotEmpty(t, fingerprint)
}

func TestTeamTransferRetryExpiryAndFreshControlSession(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "retry-boundary")
	job := confirmTransfer(t, a, b, team)
	for attempt := 1; attempt <= transfer.MaxRetries; attempt++ {
		claim, err := b.Store.Claim(t.Context(), "retry-clock-worker", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.NoError(t, b.Store.FinishAttempt(t.Context(), *claim, nil, "peer_incomplete_body", true))
		current, err := b.Store.GetJob(t.Context(), job.ID)
		require.NoError(t, err)
		require.Equal(t, attempt, current.Attempts)
		if attempt < transfer.MaxRetries {
			require.Equal(t, transfer.AwaitingSource, current.Phase)
		} else {
			require.Equal(t, transfer.Interrupted, current.Phase)
		}
	}
	session, err := b.Authority.CreateTokenSession(t.Context(), "control-transfer-fixture")
	require.NoError(t, err)
	fresh, err := b.Authority.ControlTransferActor(t.Context(), session.SessionToken, session.CSRFToken)
	require.NoError(t, err)
	require.False(t, transfer.SameActor(b.Actor, *fresh))
	resumed, err := b.Service.Resume(t.Context(), *fresh, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.AwaitingSource, resumed.Phase)
	require.True(t, transfer.SameActor(b.Actor, resumed.Actor))
	require.Zero(t, resumed.Attempts)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_jobs SET expires_at=clock_timestamp()-interval '1 microsecond' WHERE id=?", job.ID).Error
	}))
	stop := startTransferWorker(t, b.Service)
	expired := waitTransferPhase(t, b, job.ID, transfer.Attention)
	stop()
	require.Equal(t, "authorization_expired", expired.LastReason)
	require.Equal(t, transfer.AwaitingSource, expired.ResumePhase)
	_, err = b.Service.Resume(t.Context(), *fresh, job.ID)
	require.ErrorIs(t, err, transfer.ErrConflict)
	renewed, err := b.Service.Renew(t.Context(), *fresh, job.ID)
	require.NoError(t, err)
	require.True(t, renewed.ExpiresAt.After(time.Now().Add(23*time.Hour)))
	require.True(t, transfer.SameActor(b.Actor, renewed.Actor))
	require.Equal(t, transfer.Interrupted, renewed.Phase)
	idle, err := b.Store.Claim(t.Context(), "renewal-is-not-resume", time.Minute)
	require.NoError(t, err)
	require.Nil(t, idle)
	resumed, err = b.Service.Resume(t.Context(), *fresh, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.AwaitingSource, resumed.Phase)
	pairing, err := a.Store.GetPairing(t.Context(), job.PairingID)
	require.NoError(t, err)
	_, err = a.Store.ReceiveConfirmation(t.Context(), *pairing, transfer.PeerJob(*resumed))
	require.NoError(t, err)
	_, err = a.Service.Pause(t.Context(), a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	sourceRenewed, err := a.Service.Renew(t.Context(), a.Actor, job.ID)
	require.NoError(t, err)
	require.True(t, sourceRenewed.ExpiresAt.After(time.Now().Add(23*time.Hour)))
	sourceClaim, err := a.Store.Claim(t.Context(), "source-snapshot-checkpoint", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, sourceClaim)
	require.NoError(t, a.Store.BuildSnapshotBatch(t.Context(), *sourceClaim))
	require.NoError(t, a.Store.FinishAttempt(t.Context(), *sourceClaim, nil, "", false))
	snapshot, err := a.Store.GetJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Snapshotting, snapshot.Phase)
	require.Positive(t, snapshot.ProgressVersion)
	readCheckpoint := func() *snapshotCursor {
		var cursor *snapshotCursor
		require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
			var err error
			cursor, err = readSnapshotCursor(tx, job.ID)
			return err
		}))
		return cursor
	}
	checkpoint := readCheckpoint()
	require.Positive(t, checkpoint.Rows)
	interruptSource := func() {
		for range transfer.MaxRetries {
			claim, err := a.Store.Claim(t.Context(), "source-snapshot-retry", time.Minute)
			require.NoError(t, err)
			require.NotNil(t, claim)
			require.NoError(t, a.Store.FinishAttempt(t.Context(), *claim, nil, "storage_unavailable", true))
		}
		interrupted, err := a.Store.GetJob(t.Context(), job.ID)
		require.NoError(t, err)
		require.Equal(t, transfer.Interrupted, interrupted.Phase)
		require.Equal(t, transfer.Snapshotting, interrupted.ResumePhase)
		require.Equal(t, transfer.MaxRetries, interrupted.Attempts)
	}
	interruptSource()
	idle, err = a.Store.Claim(t.Context(), "source-awaits-explicit-resume", time.Minute)
	require.NoError(t, err)
	require.Nil(t, idle)
	sourceResumed, err := a.Service.Resume(t.Context(), a.Actor, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Snapshotting, sourceResumed.Phase)
	require.Zero(t, sourceResumed.Attempts)
	require.Equal(t, snapshot.ProgressVersion, sourceResumed.ProgressVersion)
	require.Equal(t, checkpoint, readCheckpoint())
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_jobs SET expires_at=clock_timestamp()-interval '1 microsecond' WHERE id=?", job.ID).Error
	}))
	stop = startTransferWorker(t, a.Service)
	sourceExpired := waitTransferPhase(t, a, job.ID, transfer.Attention)
	stop()
	require.Equal(t, "authorization_expired", sourceExpired.LastReason)
	_, err = a.Service.Resume(t.Context(), a.Actor, job.ID)
	require.ErrorIs(t, err, transfer.ErrConflict)
	sourceRenewed, err = a.Service.Renew(t.Context(), a.Actor, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Interrupted, sourceRenewed.Phase)
	sourceResumed, err = a.Service.Resume(t.Context(), a.Actor, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Snapshotting, sourceResumed.Phase)
	require.Equal(t, checkpoint, readCheckpoint())
	interruptSource()
	_, err = accesspg.NewCredentialRepository(a.App, a.RLS, nil).RevokeForTeam(t.Context(), team, key.ID)
	require.NoError(t, err)
	_, err = a.Service.Resume(t.Context(), a.Actor, job.ID)
	require.ErrorIs(t, err, transfer.ErrStale)
	_, err = a.Service.Renew(t.Context(), a.Actor, job.ID)
	require.ErrorIs(t, err, transfer.ErrStale)
	unchanged, err := a.Store.GetJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.True(t, sourceRenewed.ExpiresAt.Equal(unchanged.ExpiresAt))

}

func TestTeamTransferSecurityInvalidationRequiresExplicitSourceReopen(t *testing.T) {
	t.Run("revoke", func(t *testing.T) { checkPausedSecurityChange(t, false, false) })
	t.Run("permanent control deletion", func(t *testing.T) { checkPausedSecurityChange(t, true, false) })
	t.Run("permanent deletion after failed erase", func(t *testing.T) { checkPausedSecurityChange(t, true, true) })
}

func checkPausedSecurityChange(t *testing.T, permanent, sealed bool) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "security-invalidated-source")
	a.remember(t, key, domain.MemorySpacePrivate, "Private source retained while invalidation is reconciled")
	spare := &domain.Credential{ID: uuid.New(), TeamID: team, Name: "unaffected team credential", KeyHash: transferFixtureVerifier(t), KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], Scopes: []string{"read"}}
	require.NoError(t, accesspg.NewCredentialRepository(a.App, a.RLS, nil).CreateCredential(t.Context(), spare))
	if permanent {
		seedTransferOAuthGrants(t, a, key)
	}
	if sealed {
		store := privacypg.NewStore(a.App, a.RLS)
		require.NoError(t, store.Prepare(t.Context()))
		erase, created, err := store.RequestControlErasure(t.Context(), key.MemorySpaceID, strings.Repeat("4", 64), strings.Repeat("5", 64), "control_erasure")
		require.NoError(t, err)
		require.True(t, created)
		for attempt := 0; attempt < privacycontract.MaximumAttempts; attempt++ {
			op, err := store.ClaimNext(t.Context(), "before-transfer", time.Minute)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.Equal(t, erase.ID, op.ID)
			require.NoError(t, store.ReleaseClaim(t.Context(), op.ID, op.WorkerID, op.Fence, "database_error"))
			current, err := store.GetOperation(t.Context(), op.ID)
			require.NoError(t, err)
			if attempt+1 < privacycontract.MaximumAttempts {
				require.NotNil(t, current.NextAttemptAt)
				store.SetNow(func() time.Time { return *current.NextAttemptAt })
			} else {
				require.Equal(t, "failed", string(current.Status))
			}
		}
	}
	job := confirmTransfer(t, a, b, team)
	staged := stageTransferManually(t, a, b, job)
	require.Equal(t, transfer.Preparing, staged.Phase)
	store := privacypg.NewStore(a.App, a.RLS)
	if permanent {
		repo := accesspg.NewCredentialRepository(a.App, a.RLS, privacypg.NewCredentialDeletionRepository(a.App, a.RLS))
		svc := access.NewCredentialService(repo, nil, nil, nil)
		require.NoError(t, svc.DeleteForTeam(t.Context(), team, key.ID, nil, "control", "", ""))
		require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
			var stopped bool
			err := tx.Raw(`SELECT EXISTS(SELECT FROM credentials WHERE team_id=$1 AND id=$2 AND status='disabled')
 AND EXISTS(SELECT FROM oauth_grants WHERE team_id=$1 AND credential_id=$2 AND revoked_at IS NOT NULL)
 AND EXISTS(SELECT FROM private_retirement_intents WHERE team_id=$1 AND credential_id=$2)
 AND NOT EXISTS(SELECT FROM private_memory_erasure_operations WHERE team_id=$1 AND status<>'failed')`, team, key.ID).Row().Scan(&stopped)
			require.True(t, stopped)
			return err
		}))
		op, err := store.ClaimNext(t.Context(), "paused", time.Minute)
		require.NoError(t, err)
		require.Nil(t, op)
	} else {
		_, err := accesspg.NewCredentialRepository(a.App, a.RLS, nil).RevokeForTeam(t.Context(), team, key.ID)
		require.NoError(t, err)
	}
	invalid, err := a.Store.SourceInvalidated(t.Context(), job.ID)
	require.NoError(t, err)
	require.True(t, invalid)
	destinationIdentity, err := b.Store.Identity(t.Context())
	require.NoError(t, err)
	sourceIdentity, err := a.Store.Identity(t.Context())
	require.NoError(t, err)
	status := func() transfer.PeerStatus {
		now := time.Now().UTC()
		payload := json.RawMessage(`{}`)
		message := transfer.Message{Protocol: transfer.Protocol, Method: "POST", Route: transfer.Route, From: destinationIdentity.Public.ID, To: sourceIdentity.Public.ID, PairingID: job.PairingID, JobID: job.ID, OperationID: uuid.New(), Nonce: uuid.New(), Purpose: "status", Phase: staged.Phase, ReviewVersion: job.Review.Version, Schema: job.Review.Inventory.Schema, Selection: job.Review.Choice, SnapshotID: staged.Manifest.SnapshotID, Rows: job.Review.Inventory.Rows, Payload: payload, PayloadDigest: transfer.Digest(payload), IssuedAt: now, ExpiresAt: now.Add(time.Minute)}
		envelope, err := transfer.Seal(destinationIdentity, sourceIdentity.Public, message)
		require.NoError(t, err)
		reply, err := a.Service.HandlePeer(t.Context(), transfer.WireRequest{PairingID: job.PairingID, Envelope: envelope})
		require.NoError(t, err)
		opened, err := transfer.Open(destinationIdentity, sourceIdentity.Public, reply.Envelope, time.Now().UTC())
		require.NoError(t, err)
		var result transfer.PeerStatus
		require.NoError(t, transfer.DecodePayload(opened, &result))
		return result
	}
	staleReceipt := transfer.ReadyReceipt{Protocol: transfer.Protocol, JobID: job.ID, SourceID: job.Review.Source.ID,
		DestinationID: job.Review.Destination.ID, TeamID: team, ReviewVersion: job.Review.Version, Decision: "abort"}
	staleProof, err := transfer.Sign(sourceIdentity, staleReceipt)
	require.NoError(t, err)
	_, err = a.Store.AbortInvalidated(t.Context(), *job, staleProof)
	require.ErrorIs(t, err, transfer.ErrStale)
	unchanged, err := a.Store.GetJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Downloading, unchanged.Phase)
	require.Empty(t, unchanged.Decision)
	first := status()
	require.Equal(t, transfer.Aborted, first.Job.Phase)
	require.NotEmpty(t, first.Decision)
	second := status()
	require.True(t, first.Decision == second.Decision, "the signed abort must replay its stored receipt")
	var receipt transfer.ReadyReceipt
	require.NoError(t, transfer.Verify(sourceIdentity.Public, first.Decision, &receipt))
	require.Equal(t, "abort", receipt.Decision)
	require.Equal(t, team, receipt.TeamID)
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		var state, status string
		if err := tx.Raw("SELECT fence.state,team.status FROM team_transfer_fences fence JOIN teams team ON team.id=fence.team_id WHERE fence.job_id=?", job.ID).Row().Scan(&state, &status); err != nil {
			return err
		}
		require.Equal(t, "paused", state)
		require.Equal(t, "archived", status)
		return nil
	}))
	_, err = a.Store.ReadPart(t.Context(), job.ID, staged.Manifest.SnapshotID, 0)
	require.ErrorIs(t, err, transfer.ErrDenied)
	reopened, err := a.Service.Cancel(t.Context(), a.Actor, job.ID)
	require.NoError(t, err)
	require.Equal(t, "source_reopened", reopened.LastReason)
	revoked, err := accesspg.NewCredentialRepository(a.App, a.RLS, nil).GetActiveByPrefix(t.Context(), key.KeyPrefix)
	require.NoError(t, err)
	require.Nil(t, revoked)
	unaffected, err := accesspg.NewCredentialRepository(a.App, a.RLS, nil).GetByIDForTeam(t.Context(), team, spare.ID)
	require.NoError(t, err)
	require.NotNil(t, unaffected)
	if permanent {
		// Reopening the source leaves staged copies on both hosts. Complete
		// their separately approved disposal before claiming local retirement.
		clearHandoffStaging(t, a, b, job.ID)
		op, err := store.ClaimNext(t.Context(), "reopened", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, op)
		require.Equal(t, &key.MemorySpaceGeneration, op.TargetGeneration)
		require.True(t, op.RetireSpace)
		require.Equal(t, &key.ID, op.TargetCredentialID)
	}
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM teams WHERE id=?", team).Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
}

func TestTeamTransferPublicationKeepsUnrelatedWritersAvailable(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "publication-lock-source")
	existing, _ := b.team(t, "unrelated-writer")
	a.remember(t, key, domain.MemorySpacePrivate, "Canonical data staged while unrelated writers remain available")
	job := confirmTransfer(t, a, b, team)
	staged := stageTransferManually(t, a, b, job)
	identity, err := b.Store.Identity(t.Context())
	require.NoError(t, err)
	ready, release := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	rollback := errors.New("publication fixture rollback")
	go func() {
		result <- b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
			if err := b.Store.publishRowsTx(tx, identity, *staged); err != nil {
				return err
			}
			close(ready)
			select {
			case <-release:
				return rollback
			case <-t.Context().Done():
				return t.Context().Err()
			}
		})
	}()
	select {
	case <-ready:
	case err := <-result:
		require.NoError(t, err)
		return
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("publication preparation did not reach the locked boundary")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	unrelated := &domain.Credential{ID: uuid.New(), TeamID: existing, Name: "concurrent unrelated writer", KeyHash: transferFixtureVerifier(t), KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], Scopes: []string{"read"}}
	writeErr := accesspg.NewCredentialRepository(b.App, b.RLS, nil).CreateCredential(ctx, unrelated)
	cancel()
	close(release)
	require.ErrorIs(t, <-result, rollback)
	require.NoError(t, writeErr)
	loaded, err := accesspg.NewCredentialRepository(b.App, b.RLS, nil).GetActiveByPrefix(t.Context(), unrelated.KeyPrefix)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.NoError(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM teams WHERE id=?", team).Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
}

func TestTeamTransferNewProvidersAndMappingsStayDisabled(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, _ := a.team(t, "new-provider-source")
	_, _ = b.team(t, "existing-host-team")
	provider, _, mapping := a.sso(t, team, "new-destination-person")
	provider.EntitlementLookup = &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles", ProjectID: "source-project", OrganizationID: "source-organization", CredentialAlias: "SOURCE_ONLY"}
	require.NoError(t, accesspg.NewSSORepository(a.App, a.RLS).UpdateProvider(t.Context(), provider))
	directory := accesspg.NewDirectoryIdentityRepository(a.App, a.RLS)
	connector := &domain.DirectoryConnector{ProviderID: provider.ID, Status: domain.DirectoryConnectorActive, GroupPattern: "^(?P<team>.+?)(?P<role>ManagerPermission)$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{"ManagerPermission": {Role: "manager", Scopes: []string{"read", "write"}}}, MaxAutoTeams: 5, CredentialVersion: 1}
	require.NoError(t, directory.CreateDirectoryConnector(t.Context(), connector))
	group, err := directory.UpsertDirectoryGroup(t.Context(), domain.DirectoryGroup{ConnectorID: connector.ID, ExternalID: mapping.GroupID, DisplayName: "ResearchManagerPermission", Active: true})
	require.NoError(t, err)
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE teams SET directory_managed=true,directory_connector_id=?,directory_group_id=? WHERE id=?", connector.ID, group.ID, team).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE sso_group_mappings SET origin='directory' WHERE id=?", mapping.ID).Error
	}))
	job := confirmTransfer(t, a, b, team)
	staged := stageTransferManually(t, a, b, job)
	identity, err := b.Store.Identity(t.Context())
	require.NoError(t, err)
	rollback := errors.New("disabled-provider publication fixture rollback")
	require.ErrorIs(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
		if err := b.Store.publishRowsTx(tx, identity, *staged); err != nil {
			return err
		}
		var enabled, mappingEnabled, managed, unbound bool
		if err := tx.Raw("SELECT provider.enabled,mapping.enabled,team.directory_managed,provider.client_secret_env='' AND provider.entitlement_lookup IS NULL AND team.directory_connector_id IS NULL AND team.directory_group_id IS NULL FROM sso_providers provider JOIN sso_group_mappings mapping ON mapping.provider_id=provider.id JOIN teams team ON team.id=mapping.team_id WHERE provider.id=? AND team.id=?", provider.ID, team).Row().Scan(&enabled, &mappingEnabled, &managed, &unbound); err != nil {
			return err
		}
		require.False(t, enabled)
		require.False(t, mappingEnabled)
		require.False(t, managed)
		require.True(t, unbound)
		return rollback
	}), rollback)
	require.Zero(t, b.Provider.calls.Load())
}

func TestTeamTransferActiveTransactionKeepsLeaseRenewalAndRejectsExpiredCommit(t *testing.T) {
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, _ := a.team(t, "lease-transaction-source")
	job := confirmTransfer(t, a, b, team)
	pairing, err := a.Store.GetPairing(t.Context(), job.PairingID)
	require.NoError(t, err)
	_, err = a.Store.ReceiveConfirmation(t.Context(), *pairing, transfer.PeerJob(*job))
	require.NoError(t, err)
	_, err = a.Service.Pause(t.Context(), a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	claim, err := a.Store.Claim(t.Context(), "long-database-batch", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	ready, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
			current, err := checkLeaseTx(tx, *claim)
			if err != nil {
				return err
			}
			if err := tx.Exec("INSERT INTO team_transfer_snapshot_cursors(job_id,snapshot_id) VALUES(?,?)", job.ID, uuid.New()).Error; err != nil {
				return err
			}
			close(ready)
			select {
			case <-release:
			case <-t.Context().Done():
				return t.Context().Err()
			}
			current.ProgressVersion++
			return saveJobTx(tx, *current)
		})
	}()
	select {
	case <-ready:
	case err := <-done:
		require.NoError(t, err)
		return
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("worker transaction did not reach its fence")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	renewErr := a.Store.RenewLease(ctx, *claim, time.Minute)
	cancel()
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_jobs SET lease_until=clock_timestamp()-interval '1 microsecond' WHERE id=?", job.ID).Error
	}))
	skipped, claimErr := a.Store.Claim(t.Context(), "attempted-takeover", time.Minute)
	close(release)
	require.ErrorIs(t, <-done, transfer.ErrLeaseLost)
	require.NoError(t, renewErr)
	require.NoError(t, claimErr)
	require.Nil(t, skipped)
	replacement, err := a.Store.Claim(t.Context(), "successful-takeover", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, replacement)
	require.Greater(t, replacement.LeaseGeneration, claim.LeaseGeneration)
	require.NoError(t, a.RLS.WithSystemTx(t.Context(), a.App, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Raw("SELECT count(*) FROM team_transfer_snapshot_cursors WHERE job_id=?", job.ID).Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
}

func TestHeadingTransferConsent(t *testing.T) {
	t.Run("review_freshness", func(t *testing.T) {
		ctx := t.Context()
		a, b := newTransferDatabase(t), newTransferDatabase(t)
		for _, changed := range []bool{false, true} {
			team, key := a.team(t, "heading-review-"+uuid.NewString())
			a.rememberParts(t, key, domain.MemorySpacePrivate, "Atlas\n", "Storage moved.")
			require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
				return tx.Exec("UPDATE remember_headings SET checked_at=now()-interval '2 days' WHERE team_id=?", team).Error
			}))
			job := confirmTransfer(t, a, b, team)
			pairing, err := a.Store.GetPairing(ctx, job.PairingID)
			require.NoError(t, err)
			_, err = a.Store.ReceiveConfirmation(ctx, *pairing, transfer.PeerJob(*job))
			require.NoError(t, err)
			n, _, err := a.Knowledge.WithHeadingPass(ctx, "fixture", func(context.Context, knowledgecontract.HeadingWork, knowledgecontract.HeadingItem) error {
				t.Fatal("healthy heading unexpectedly required provider work")
				return nil
			})
			require.NoError(t, err)
			require.Zero(t, n)
			require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
				var checked bool
				if err := tx.Raw("SELECT checked_at>now()-interval '1 day' FROM remember_headings WHERE team_id=?", team).Row().Scan(&checked); err != nil {
					return err
				}
				require.True(t, checked)
				if changed {
					return tx.Exec("DELETE FROM recall_heading_vectors WHERE team_id=?", team).Error
				}
				return nil
			}))
			paused, err := a.Store.ApprovePause(ctx, a.Actor, job.ID, job.Review.Version)
			require.NoError(t, err)
			if changed {
				require.Equal(t, transfer.ReviewRequired, paused.Phase)
				require.Equal(t, "source_changed", paused.LastReason)
			} else {
				require.Equal(t, transfer.Snapshotting, paused.Phase)
			}
		}
	})
	t.Run("restart_and_provider_change", func(t *testing.T) { testRebuildRestartAndChangedContract(t, true) })
	t.Run("private_erasure", headingTransferErasure)
	t.Run("declined", func(t *testing.T) {
		a, b := newTransferDatabase(t), newTransferDatabaseWithSearch(t, "declined-model", 4)
		team, key := a.team(t, "heading-declined")
		a.rememberParts(t, key, domain.MemorySpacePrivate, "Atlas\n", "Storage moved.")
		job := confirmTransfer(t, a, b, team)
		staged := stageTransferManually(t, a, b, job)
		require.Equal(t, transfer.AwaitingRebuild, staged.Phase)
		declined, err := b.Service.Cancel(t.Context(), b.Actor, job.ID)
		require.NoError(t, err)
		require.Equal(t, "destination_declined", declined.LastReason)
		require.False(t, declined.Activated)
		require.Zero(t, b.Provider.calls.Load())
	})
	t.Run("unrelated_team", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		a, b := newTransferDatabase(t), newTransferDatabase(t)
		moving, _ := a.team(t, "moving")
		other, key := a.team(t, "housekeeping")
		a.rememberParts(t, key, domain.MemorySpacePrivate, "Atlas\n", "Storage moved.")
		require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
			return tx.Exec("DELETE FROM recall_heading_vectors WHERE team_id=?", other).Error
		}))
		job := confirmTransfer(t, a, b, moving)
		pairing, err := a.Store.GetPairing(ctx, job.PairingID)
		require.NoError(t, err)
		_, err = a.Store.ReceiveConfirmation(ctx, *pairing, transfer.PeerJob(*job))
		require.NoError(t, err)
		n, _, err := a.Knowledge.WithHeadingPass(ctx, "fixture", func(ctx context.Context, _ knowledgecontract.HeadingWork, item knowledgecontract.HeadingItem) error {
			require.Equal(t, other.String(), item.TeamID)
			var available bool
			require.NoError(t, a.Admin.Raw("SELECT pg_try_advisory_xact_lock(hashtextextended(?::text,573))", other.String()).Row().Scan(&available))
			require.False(t, available)
			paused, err := a.Store.ApprovePause(ctx, a.Actor, job.ID, job.Review.Version)
			require.NoError(t, err)
			require.Equal(t, transfer.Snapshotting, paused.Phase)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 1, n)
	})
	t.Run("expired_while_draining", func(t *testing.T) {
		ctx := t.Context()
		a, b := newTransferDatabase(t), newTransferDatabase(t)
		team, _ := a.team(t, "expiring-pause")
		job := confirmTransfer(t, a, b, team)
		pairing, err := a.Store.GetPairing(ctx, job.PairingID)
		require.NoError(t, err)
		_, err = a.Store.ReceiveConfirmation(ctx, *pairing, transfer.PeerJob(*job))
		require.NoError(t, err)
		done := make(chan error, 1)
		require.NoError(t, a.Admin.Transaction(func(lock *gorm.DB) error {
			require.NoError(t, lock.Exec("SELECT pg_advisory_xact_lock_shared(hashtextextended(?::text,573))", team.String()).Error)
			expiry := time.Now().UTC().Add(2 * time.Second)
			require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
				return tx.Exec("UPDATE team_transfer_jobs SET expires_at=? WHERE id=?", expiry, job.ID).Error
			}))
			go func() { _, err := a.Store.ApprovePause(ctx, a.Actor, job.ID, job.Review.Version); done <- err }()
			require.Eventually(t, func() bool {
				var waiting bool
				return lock.Raw(`SELECT EXISTS(SELECT FROM pg_locks WHERE locktype='advisory' AND NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Row().Scan(&waiting) == nil && waiting
			}, time.Second, 10*time.Millisecond)
			<-time.After(time.Until(expiry))
			return nil
		}))
		require.ErrorIs(t, <-done, transfer.ErrDenied)
		active, err := accesspg.NewTeamRepository(a.App, a.RLS).GetByID(ctx, team)
		require.NoError(t, err)
		require.Equal(t, "active", active.Status)
	})
	a := newTransferDatabase(t)
	for _, mode := range []string{"compatible", "changed_model"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			model, width := a.Provider.model, a.Provider.dimensions
			rebuild := mode == "changed_model"
			if rebuild {
				model, width = "heading-destination", 4
			}
			b := newTransferDatabaseWithSearch(t, model, width)
			team, key := a.team(t, "heading-"+mode)
			a.rememberParts(t, key, domain.MemorySpacePrivate, "  Atlas\n", "Storage moved.")
			if !rebuild {
				a.rememberParts(t, key, domain.MemorySpacePrivate, "Undecided\n", "Legacy transfer.")
				require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
					if err := tx.Exec(`DELETE FROM recall_heading_vectors v USING remember_headings h WHERE v.team_id=? AND h.team_id=v.team_id AND h.decision_id=v.decision_id AND h.heading='Undecided'`, team).Error; err != nil {
						return err
					}
					return tx.Exec("DELETE FROM remember_headings WHERE team_id=? AND heading='Undecided'", team).Error
				}))
			}
			job := confirmTransfer(t, a, b, team)
			staged := stageTransferManually(t, a, b, job)
			require.Zero(t, b.Provider.calls.Load())
			if rebuild {
				require.Equal(t, transfer.AwaitingRebuild, staged.Phase)
				require.NotNil(t, staged.RebuildReview)
				require.EqualValues(t, 3, staged.RebuildReview.PrivateDocuments)
				require.Contains(t, staged.RebuildReview.Disclosure, "heading-prefixed")
				_, err := b.Service.Rebuild(ctx, b.Actor, job.ID, "stale")
				require.Error(t, err)
				require.Zero(t, b.Provider.calls.Load())
				_, err = b.Service.Rebuild(ctx, b.Actor, job.ID, staged.RebuildReview.Version)
				require.NoError(t, err)
			} else {
				require.Nil(t, staged.RebuildReview)
			}
			startTransferWorker(t, b.Service)
			waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
			_, err := a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
			require.NoError(t, err)
			require.True(t, waitTransferPhase(t, b, job.ID, transfer.Completed).Activated)
			waitTransferPhase(t, a, job.ID, transfer.Completed)
			require.Equal(t, rebuild, b.Provider.calls.Load() > 0)
			require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
				var count int
				err := tx.Raw(`SELECT count(*) FROM recall_heading_vectors v JOIN search_index_generations g USING(search_index_generation_id,embedding_contract_id)
 JOIN search_documents d ON d.team_id=v.team_id AND d.source_id=v.fragment_id AND d.document_hash=v.document_hash AND d.document_version=v.document_version
 AND d.embedding_contract_id=v.embedding_contract_id WHERE v.team_id=? AND g.activation_state='active' AND vector_dims(v.embedding)=? AND v.input_hash=?`, team, width, knowledgecontract.HeadingInputHash("  Atlas\nStorage moved.")).Row().Scan(&count)
				if err != nil {
					return err
				}
				require.Equal(t, 1, count)
				return nil
			}))
			if !rebuild {
				require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
					var originals int
					if err := tx.Raw("SELECT count(*) FROM remember_submitted_items i LEFT JOIN remember_headings h USING(team_id,source_item_id) WHERE i.team_id=? AND h.local_heading_intake IS NOT TRUE", team).Row().Scan(&originals); err != nil {
						return err
					}
					require.Equal(t, 2, originals)
					// Simulate a destination activation clock behind the source.
					return tx.Exec(`UPDATE team_transfer_fences SET updated_at=(SELECT min(created_at)-interval '1 second' FROM remember_submitted_items WHERE team_id=?) WHERE team_id=?`, team, team).Error
				}))
				calls := 0
				_, _, err := b.Knowledge.WithHeadingPass(ctx, "fixture", func(context.Context, knowledgecontract.HeadingWork, knowledgecontract.HeadingItem) error {
					calls++
					return nil
				})
				require.NoError(t, err)
				require.Zero(t, calls)
			}
		})
	}
}
