//go:build integration

package postgres

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var equivalenceCluster testfixture.Cluster

func TestMain(m *testing.M) {
	status := m.Run()
	if err := equivalenceCluster.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "Equivalence PostgreSQL process cleanup failed")
		status = 1
	}
	os.Exit(status)
}

func migrateGroups(ctx context.Context, admin *gorm.DB) error {
	migrator, err := storage.NewMigrator(admin)
	if err != nil {
		return err
	}
	return migrator.RunUp(ctx)
}

type equivalenceFixture struct {
	admin       *gorm.DB
	app         *gorm.DB
	rls         *storage.RLS
	store       *Store
	knowledge   *knowledge.Store
	team        string
	credentials []*domain.Credential
	owners      []string
	space       string
	generation  int64
}

func newEquivalenceFixture(t *testing.T) *equivalenceFixture {
	t.Helper()
	if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		t.Skip("set DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 for disposable equivalence PostgreSQL cases")
	}
	clone, err := equivalenceCluster.New(t.Context(), migrateGroups)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, clone.Close()) })
	admin, app := clone.Admin, clone.App
	rls := storage.NewRLS()
	fixture := &equivalenceFixture{admin: admin, app: app, rls: rls, store: NewStore(app, rls), knowledge: knowledge.NewStore(app, rls)}
	started := time.Now()
	team := &domain.Team{Name: "equivalence-" + uuid.NewString()}
	require.NoError(t, access.NewTeamRepository(admin, rls).Create(context.Background(), team))
	fixture.team = team.ID.String()
	for index := 0; index < 2; index++ {
		credential := &domain.Credential{ID: uuid.New(), TeamID: team.ID, Name: fmt.Sprintf("owner-%d", index), KeyHash: "synthetic-" + uuid.NewString(), KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}
		require.NoError(t, access.NewCredentialRepository(admin, rls, nil).CreateCredential(t.Context(), credential))
		fixture.owners = append(fixture.owners, credential.ID.String())
		fixture.credentials = append(fixture.credentials, credential)
	}
	require.NoError(t, rls.WithSystemTx(context.Background(), admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT id::text,generation FROM memory_spaces WHERE team_id=?::uuid AND kind='team_shared'`, fixture.team).Row().Scan(&fixture.space, &fixture.generation)
	}))
	testfixture.FixtureDiagnostic(t.Context(), "population", t.Name(), started, nil)
	return fixture
}

func (f *equivalenceFixture) actor(owner int, role string) context.Context {
	credential := f.credentials[owner]
	return requestctx.WithActor(context.Background(), requestctx.Actor{
		TeamID: credential.TeamID, OwnerID: credential.OwnerID, IdentityID: credential.ActorIdentityID,
		MembershipID: credential.MembershipID, CredentialID: &credential.ID, KeyRevision: credential.KeyRevision, ReadRevision: credential.ReadRevision, AuthMethod: "api_key",
		Role: role, Grants: credential.Scopes, AllowedSpaces: credential.MemorySpaces(),
	})
}

func (f *equivalenceFixture) evidence(t *testing.T, owner int, text string) knowledgecontract.EvidenceIngestResult {
	t.Helper()
	result, err := f.knowledge.CreateIngestForTest(context.Background(), knowledgecontract.CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[owner], IdempotencyKey: uuid.NewString(), RequestHash: testHash(text), Evidence: []knowledgecontract.EvidenceInput{{Content: text}}})
	require.NoError(t, err)
	return *result
}

func (f *equivalenceFixture) source(t *testing.T, handle contract.SourceHandle) contract.SourceDependency {
	t.Helper()
	sources, err := f.store.ReadSources(context.Background(), f.team, []contract.SourceHandle{handle})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := contract.SourceFingerprint(sources[0])
	require.NoError(t, err)
	return contract.SourceDependency{SourceHandle: handle, Fingerprint: fingerprint}
}

func testPublication(key string, revision int64, changes ...contract.Change) contract.Publication {
	return contract.Publication{OperationKey: key, ExpectedRevision: revision, Reason: "synthetic equivalence fixture", Changes: changes}
}

func (f *equivalenceFixture) canonicalSnapshot(t *testing.T) map[string]string {
	t.Helper()
	result := map[string]string{}
	for _, table := range []string{"evidence_fragments", "evidence_occurrences", "evidence_sources", "evidence_source_revisions", "evidence_lifecycle_events", "evidence_quarantines"} {
		var value string
		require.NoError(t, f.admin.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(row) ORDER BY to_jsonb(row)::text)::text,'[]') FROM `+table+` AS row WHERE team_id=?::uuid`, f.team).Row().Scan(&value))
		result[table] = value
	}
	return result
}

func retryEquivalence[T any](t *testing.T, f *equivalenceFixture, op func(*Store) (T, error)) T {
	t.Helper()
	return testfixture.RetriedResult(t, f.app, func(d *gorm.DB) (T, error) { return op(NewStore(d, f.rls)) })
}
