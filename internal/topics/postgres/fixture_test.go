package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/pressly/goose/v3"
	goosedb "github.com/pressly/goose/v3/database"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var topicCluster testfixture.Cluster

func TestMain(m *testing.M) {
	status := storage.RunLegacyMigrationTests(m.Run)
	if err := topicCluster.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "Topic PostgreSQL process cleanup failed")
		status = 1
	}
	os.Exit(status)
}

func migrateTopics(ctx context.Context, admin *gorm.DB) error {
	migrator, err := storage.NewMigrator(admin)
	if err != nil {
		return err
	}
	return migrator.RunUp(ctx)
}

type ontologyFixture struct {
	admin       *gorm.DB
	app         *gorm.DB
	rls         *storage.RLS
	store       *Store
	knowledge   *knowledge.Store
	historical  bool
	team        string
	credentials []*domain.Credential
	owners      []string
	space       string
	generation  int64
}

func newOntologyFixture(t *testing.T) *ontologyFixture {
	return newOntologyFixtureWithInstaller(t, nil)
}

func newOntologyFixtureWithInstaller(t *testing.T, install func(*gorm.DB)) *ontologyFixture {
	t.Helper()
	if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		t.Skip("set DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 for disposable ontology PostgreSQL cases")
	}
	var admin, app *gorm.DB
	if install == nil {
		clone, err := topicCluster.New(t.Context(), migrateTopics)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, clone.Close()) })
		admin, app = clone.Admin, clone.App
	} else {
		container, dsn, err := testfixture.StartDedicated(t.Context())
		if container != nil {
			t.Cleanup(func() { require.NoError(t, container.Terminate(context.Background())) })
		}
		require.NoError(t, err)
		admin, err = gorm.Open(gormpostgres.Open(dsn), &gorm.Config{})
		require.NoError(t, err)
		install(admin)
		require.NoError(t, admin.Exec(`CREATE ROLE ontology_app LOGIN PASSWORD 'ontology_test' NOSUPERUSER NOBYPASSRLS;
		GRANT USAGE ON SCHEMA public TO ontology_app;
		GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO ontology_app;
		ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT,INSERT,UPDATE,DELETE ON TABLES TO ontology_app;
		GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA public TO ontology_app;
		ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE,SELECT ON SEQUENCES TO ontology_app;
		GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(UUID,UUID) TO ontology_app;
		GRANT EXECUTE ON FUNCTION dense_mem_lock_memory_space(UUID,UUID) TO ontology_app`).Error)
		parsed, err := url.Parse(dsn)
		require.NoError(t, err)
		parsed.User = url.UserPassword("ontology_app", "ontology_test")
		app, err = gorm.Open(gormpostgres.Open(parsed.String()), &gorm.Config{})
		require.NoError(t, err)
		t.Cleanup(func() {
			db, err := app.DB()
			require.NoError(t, err)
			require.NoError(t, db.Close())
			db, err = admin.DB()
			require.NoError(t, err)
			require.NoError(t, db.Close())
		})
	}
	rls := storage.NewRLS()
	fixture := &ontologyFixture{admin: admin, app: app, rls: rls, store: NewStore(app, rls), knowledge: knowledge.NewStore(app, rls), historical: install != nil}
	started := time.Now()
	team := &domain.Team{Name: "ontology-" + uuid.NewString()}
	require.NoError(t, access.NewTeamRepository(admin, rls).Create(context.Background(), team))
	fixture.team = team.ID.String()
	for index := 0; index < 2; index++ {
		credential := &domain.Credential{ID: uuid.New(), TeamID: team.ID, Name: fmt.Sprintf("owner-%d", index), KeyHash: "synthetic-" + uuid.NewString(), KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}
		fixture.createCredential(t, credential)
		fixture.owners = append(fixture.owners, credential.ID.String())
		fixture.credentials = append(fixture.credentials, credential)
	}
	require.NoError(t, rls.WithSystemTx(context.Background(), admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT id::text,generation FROM memory_spaces WHERE team_id=?::uuid AND kind='team_shared'`, fixture.team).Row().Scan(&fixture.space, &fixture.generation)
	}))
	testfixture.FixtureDiagnostic(t.Context(), "population", t.Name(), started, nil)
	return fixture
}

func (f *ontologyFixture) createCredential(t *testing.T, credential *domain.Credential) {
	t.Helper()
	if f.historical {
		require.NoError(t, testfixture.CreateLegacyCredential(t.Context(), f.admin, f.rls, credential))
		return
	}
	require.NoError(t, access.NewCredentialRepository(f.admin, f.rls, nil).CreateCredential(t.Context(), credential))
}

// Exercise ontology rollback guards without crossing unrelated irreversible migration boundaries.
func ontologyMigrationProvider(t *testing.T, db *gorm.DB) *goose.Provider {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(storage.LegacyMigrationsDir(), "v2_6", "*_ontology_*.sql"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	files := fstest.MapFS{}
	for _, path := range paths {
		// This queue-only migration has no schema to unwind and explicitly refuses Down.
		if filepath.Base(path) == "20261108010000_ontology_refinement_refresh.sql" {
			continue
		}
		contents, err := os.ReadFile(path)
		require.NoError(t, err)
		files[filepath.Base(path)] = &fstest.MapFile{Data: contents}
	}
	sqlDB, err := db.DB()
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, files,
		goose.WithDisableGlobalRegistry(true), goose.WithAllowOutofOrder(true))
	require.NoError(t, err)
	return provider
}

func rollbackOntologySchemaTo(t *testing.T, db *gorm.DB, target int64) error {
	t.Helper()
	ctx := context.Background()
	if target < 20261011220000 {
		if err := db.Exec(`DROP VIEW IF EXISTS ontology_draft_head_records, ontology_draft_revision_records`).Error; err != nil {
			return err
		}
	}
	provider := ontologyMigrationProvider(t, db)
	versions, err := goosedb.NewStore(goosedb.DialectPostgres, "goose_db_version")
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	applied, err := versions.ListMigrations(ctx, sqlDB)
	if err != nil {
		return err
	}
	sources := provider.ListSources()
	slices.Reverse(sources)
	for _, source := range sources {
		if source.Version <= target {
			break
		}
		if !slices.ContainsFunc(applied, func(version *goosedb.ListMigrationsResult) bool { return version.Version == source.Version }) {
			continue
		}
		if _, err := provider.ApplyVersion(ctx, source.Version, false); err != nil {
			return err
		}
	}
	return nil
}

func (f *ontologyFixture) actor(owner int, role string) context.Context {
	credential := f.credentials[owner]
	return requestctx.WithActor(context.Background(), requestctx.Actor{
		TeamID: credential.TeamID, OwnerID: credential.OwnerID, IdentityID: credential.ActorIdentityID,
		MembershipID: credential.MembershipID, CredentialID: &credential.ID, KeyRevision: credential.KeyRevision, ReadRevision: credential.ReadRevision, AuthMethod: "api_key",
		Role: role, Grants: credential.Scopes, AllowedSpaces: credential.MemorySpaces(),
	})
}

func (f *ontologyFixture) evidence(t *testing.T, owner int, text string) knowledgecontract.EvidenceIngestResult {
	t.Helper()
	result, err := f.knowledge.CreateIngestForTest(context.Background(), knowledgecontract.CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[owner], IdempotencyKey: uuid.NewString(), RequestHash: testHash(text), Evidence: []knowledgecontract.EvidenceInput{{Content: text}}})
	require.NoError(t, err)
	return *result
}

func (f *ontologyFixture) evidenceAt(t *testing.T, owner int, text, created string) topic.SourceHandle {
	t.Helper()
	seed := f.evidence(t, owner, text)
	ingestID, fragmentID := uuid.NewString(), uuid.NewString()
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO knowledge_ingests
			(ingest_id,team_id,owner_profile_id,space_id,space_generation,request_hash,source_summary,status,metadata,created_at,updated_at,completed_at)
			SELECT ?::uuid,team_id,owner_profile_id,space_id,space_generation,request_hash,source_summary,status,metadata,?::timestamptz,?::timestamptz,?::timestamptz
			FROM knowledge_ingests WHERE team_id=?::uuid AND ingest_id=?::uuid`, ingestID, created, created, created, f.team, seed.IngestID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO evidence_fragments
			(fragment_id,team_id,ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash,source_type,authority,source_ref,labels,metadata,force_insert,created_at)
			SELECT ?::uuid,team_id,?::uuid,owner_profile_id,space_id,space_generation,0,content,content_hash,source_type,authority,source_ref,labels,metadata,true,?::timestamptz
			FROM evidence_fragments WHERE team_id=?::uuid AND fragment_id=?::uuid`, fragmentID, ingestID, created, f.team, seed.Evidence[0].FragmentID).Error
	}))
	return topic.SourceHandle{Kind: topic.EvidenceSource, ID: fragmentID, Version: 1}
}

func (f *ontologyFixture) source(t *testing.T, handle topic.SourceHandle) topic.SourceDependency {
	t.Helper()
	sources, err := f.store.ReadSources(context.Background(), f.team, []topic.SourceHandle{handle})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	fingerprint, err := topic.SourceFingerprint(sources[0])
	require.NoError(t, err)
	return topic.SourceDependency{SourceHandle: handle, Fingerprint: fingerprint}
}

func testHash(text string) string {
	digest := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(digest[:])
}
func testTopic(key string) topic.Record {
	return topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: key, Label: key}}
}
func testPublication(key string, revision int64, changes ...topic.Change) topic.Publication {
	return topic.Publication{OperationKey: key, ExpectedRevision: revision, Reason: "synthetic ontology fixture", Changes: changes}
}

func (f *ontologyFixture) canonicalSnapshot(t *testing.T) map[string]string {
	t.Helper()
	result := map[string]string{}
	for _, table := range []string{"evidence_fragments", "evidence_occurrences", "evidence_sources", "evidence_source_revisions", "evidence_lifecycle_events", "evidence_quarantines"} {
		var value string
		require.NoError(t, f.admin.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(row) ORDER BY to_jsonb(row)::text)::text,'[]') FROM `+table+` AS row WHERE team_id=?::uuid`, f.team).Row().Scan(&value))
		result[table] = value
	}
	return result
}
