//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	organization "github.com/markhuangai/dense-mem/internal/equivalence"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	equivalence "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	equivalencepg "github.com/markhuangai/dense-mem/internal/equivalence/postgres"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type recallEquivalenceFixture struct {
	admin, app  *gorm.DB
	rls         *storage.RLS
	team, space string
	generation  int64
	owners      []string
	credentials []*domain.Credential
	search      *searchFixtureStore
	knowledge   *knowledgepostgres.Store
	groupStore  *equivalencepg.Store
}

func newRecallEquivalenceFixture(t testing.TB) *recallEquivalenceFixture {
	t.Helper()
	fixture := newRecallEquivalenceFixtureWithoutSearchContract(t)
	insertSearchTestContract(t, fixture.admin, fixture.rls, "equivalence recall", 3, "exact", "")
	return fixture
}

func newRecallEquivalenceFixtureWithoutSearchContract(t testing.TB) *recallEquivalenceFixture {
	t.Helper()
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	t.Cleanup(cleanup)
	f := &recallEquivalenceFixture{admin: admin, app: app, rls: rls}
	f.team = createLedgerTeam(t, admin, rls, "equivalence recall")
	for _, name := range []string{"A", "B", "C"} {
		owner := createLedgerProfile(t, admin, rls, f.team, name)
		credential, err := access.NewCredentialRepository(admin, rls, nil).GetByIDForTeam(context.Background(), uuid.MustParse(f.team), uuid.MustParse(owner))
		require.NoError(t, err)
		f.owners = append(f.owners, owner)
		f.credentials = append(f.credentials, credential)
	}
	require.NoError(t, rls.WithSystemTx(context.Background(), admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT id::text,generation FROM memory_spaces WHERE team_id=?::uuid AND kind='team_shared'`, f.team).Row().Scan(&f.space, &f.generation)
	}))
	f.search = newSearchFixtureStore(app, rls)
	f.knowledge = knowledgepostgres.NewStore(app, rls)
	f.groupStore = equivalencepg.NewStore(app, rls)
	f.search.recall.WithOrganizationReader(func() OrganizationReader { return f.groupStore.NewRecallReader() })
	return f
}

func (f *recallEquivalenceFixture) actor(owner int, role string) context.Context {
	credential := f.credentials[owner]
	return requestctx.WithActor(context.Background(), requestctx.Actor{
		TeamID: credential.TeamID, OwnerID: credential.OwnerID, Role: role,
		IdentityID: credential.ActorIdentityID, MembershipID: credential.MembershipID,
		CredentialID: &credential.ID, KeyRevision: credential.KeyRevision, ReadRevision: credential.ReadRevision, AuthMethod: "api_key",
		Grants: []string{"read", "write"}, AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.MustParse(f.space), Kind: domain.MemorySpaceTeamShared, Generation: f.generation}},
	})
}

func (f *recallEquivalenceFixture) evidence(t testing.TB, owner int, text string, metadata map[string]any) equivalence.SourceHandle {
	t.Helper()
	ctx := context.Background()
	ingest, err := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{
		TeamID: f.team, OwnerProfileID: f.owners[owner], IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(text + uuid.NewString()),
		Evidence: []knowledge.EvidenceInput{{FragmentID: uuid.NewString(), Content: text, ForceInsert: true, SourceType: "document", Metadata: metadata}},
	})
	require.NoError(t, err)
	fragment := ingest.Evidence[0]
	document, err := f.search.UpsertSearchDocument(ctx, knowledge.UpsertSearchDocumentInput{TeamID: f.team, OwnerProfileID: f.owners[owner], SourceKind: "evidence", SourceID: fragment.FragmentID, SourceVersion: 1, DocumentText: text})
	require.NoError(t, err)
	if document.SearchState == "pending" {
		completeSearchDocumentsForTest(t, f.search, f.team, map[string][]float32{document.SearchDocumentID: {1, 0, 0}})
	}
	return equivalence.SourceHandle{Kind: equivalence.EvidenceSource, ID: fragment.FragmentID, Version: 1}
}

func (f *recallEquivalenceFixture) organizer(t testing.TB, meanings map[string]string) (*organization.Service, *atomic.Int32) {
	return f.organizerWithAccounting(t, meanings, false, nil)
}

func (f *recallEquivalenceFixture) organizerWithAccounting(t testing.TB, meanings map[string]string, forceDistinct bool, accounting assessment.AttemptAccounting) (*organization.Service, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var envelope struct{ Messages []struct{ Content string } }
		require.NoError(t, json.NewDecoder(r.Body).Decode(&envelope))
		var request assessment.Request
		require.GreaterOrEqual(t, len(envelope.Messages), 2)
		require.NoError(t, json.Unmarshal([]byte(envelope.Messages[1].Content), &request))
		response := assessment.Response{RequestID: request.RequestID, Definitions: []struct{}{}, Items: []struct{}{}, Equivalence: []assessment.Equivalence{}}
		items := map[string]assessment.Item{}
		for _, item := range request.Items {
			items[item.Ref] = item
		}
		for _, pair := range request.Pairs {
			if pair.RequiredRelation != "" {
				continue
			}
			relation := "distinct"
			left, right := meanings[items[pair.LeftRef].Text], meanings[items[pair.RightRef].Text]
			if !forceDistinct && left != "" && left == right {
				relation = "equivalent"
			}
			response.Equivalence = append(response.Equivalence, assessment.Equivalence{Ref: pair.Ref, Relation: relation})
		}
		encoded, err := json.Marshal(response)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": string(encoded)}}}}))
	}))
	t.Cleanup(server.Close)
	limits := assessor.DefaultSemanticAssessmentLimits()
	cfg := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: "synthetic-provider-key", AIVerifierModel: "fixture-model"}
	transport := structured.NewOpenAI(cfg, server.Client())
	return organization.NewService(f.groupStore, assessment.NewProviderWithAccounting(transport, "fixture-model", limits, accounting, 300000)), calls
}

type evidenceEquivalenceConfig bool

func (c evidenceEquivalenceConfig) EquivalenceMaintenanceRuntimeConfig(context.Context) (domain.EquivalenceMaintenanceConfig, error) {
	return domain.EquivalenceMaintenanceConfig{Enabled: bool(c)}, nil
}
