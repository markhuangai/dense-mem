//go:build integration

package migrationapp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type progressLog struct {
	file   *os.File
	logger *slog.Logger
}

func newProgressLog(t testing.TB) *progressLog {
	t.Helper()
	return newProgressLogAt(t, slog.LevelInfo)
}

func newProgressLogAt(t testing.TB, level slog.Level) *progressLog {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "progress.jsonl"))
	require.NoError(t, err)
	original := os.Stdout
	os.Stdout = file
	logger := observability.NewWithProtector(level, observability.NewCredentialProtector("progress-credential-canary"))
	os.Stdout = original
	logger = logger.With(observability.String("diagnostic_canary", "progress-credential-canary")).(*observability.Logger)
	t.Cleanup(func() { _ = file.Close() })
	return &progressLog{file: file, logger: logger.Slog()}
}
func (l *progressLog) records(t testing.TB) []map[string]any {
	t.Helper()
	body, err := os.ReadFile(l.file.Name())
	require.NoError(t, err)
	require.NotContains(t, string(body), "progress-credential-canary")
	require.NotContains(t, string(body), "Exact progress Evidence. café 🧭")
	var result []map[string]any
	for _, line := range strings.Split(string(body), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		require.Equal(t, observability.CredentialProtectionRedacted, event["diagnostic_canary"])
		result = append(result, event)
	}
	return result
}
func progressHas(t testing.TB, l *progressLog, message, phase string) bool {
	for _, event := range l.records(t) {
		if event["msg"] == message && (phase == "" || event["phase"] == phase) {
			return true
		}
	}
	return false
}

func seedProgressMigration(t testing.TB, db *gorm.DB) {
	t.Helper()
	ctx := context.Background()
	rls := postgres.NewRLS()
	team := &domain.Team{Name: "progress-fixture"}
	require.NoError(t, access.NewTeamRepository(db, rls).Create(ctx, team))
	owner := &domain.Credential{ID: uuid.New(), TeamID: team.ID, Name: "progress owner", KeyHash: "synthetic", KeyPrefix: uuid.NewString()[:20], KeySuffix: "test", Scopes: []string{"read", "write"}}
	require.NoError(t, testfixture.CreateLegacyCredential(ctx, db, rls, owner))
	var shared string
	var generation int64
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`SELECT id::text,generation,kind FROM memory_spaces WHERE team_id=?::uuid ORDER BY kind`, team.ID).Rows()
		if err != nil {
			return err
		}
		type space struct {
			id   string
			gen  int64
			kind string
		}
		var spaces []space
		for rows.Next() {
			var s space
			if err := rows.Scan(&s.id, &s.gen, &s.kind); err != nil {
				return err
			}
			spaces = append(spaces, s)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, s := range spaces {
			if s.kind == "team_shared" {
				shared = s.id
				generation = s.gen
			}
		}
		return nil
	}))
	require.NotEmpty(t, shared)
	var private string
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT id::text FROM memory_spaces WHERE team_id=?::uuid AND kind='private' LIMIT 1`, team.ID).Row().Scan(&private)
	}))
	for i, space := range []string{shared, private} {
		_, err := knowledgepostgres.NewStore(db, rls).CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: team.ID.String(), OwnerProfileID: owner.ID.String(), SpaceID: space, SpaceGeneration: generation, IdempotencyKey: fmt.Sprintf("progress-%d", i), RequestHash: "original", Evidence: []knowledge.EvidenceInput{{Content: "Exact progress Evidence. café 🧭"}}})
		require.NoError(t, err)
	}
	publication := uuid.NewString()
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO ontology_catalog_heads(team_id,shared_space_id,space_generation,revision) VALUES(?::uuid,?::uuid,?,1)`, team.ID, shared, generation).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO ontology_publications(team_id,shared_space_id,space_generation,publication_id,revision,operation_key,request_hash,origin,reason,result) VALUES(?::uuid,?::uuid,?,?::uuid,1,'progress',?,'automatic','progress fixture','{}')`, team.ID, shared, generation, publication, "sha256:"+strings.Repeat("a", 64)).Error; err != nil {
			return err
		}
		if err := insertLegacyRecords(tx, team.ID.String(), shared, generation, publication, legacyBefore); err != nil {
			return err
		}
		root, child, grandchild := uuid.NewString(), uuid.NewString(), uuid.NewString()
		for i, id := range []string{root, child, grandchild} {
			kind, body := "entity_class", `{"kind":"entity_class","version":1}`
			if i > 0 {
				kind = "override"
				target := root
				if i == 2 {
					target = child
				}
				body = fmt.Sprintf(`{"id":%q,"kind":"override","version":1,"override":{"action":"set_classification","target_id":%q}}`, id, target)
			}
			if err := tx.Exec(`INSERT INTO ontology_record_revisions(team_id,shared_space_id,space_generation,record_id,version,kind,publication_id,retired,body,fingerprint) VALUES(?::uuid,?::uuid,?,?::uuid,1,?,?::uuid,false,?::jsonb,?)`, team.ID, shared, generation, id, kind, publication, body, "sha256:"+strings.Repeat("b", 64)).Error; err != nil {
				return err
			}
		}
		return tx.Exec(`INSERT INTO ontology_record_heads(team_id,shared_space_id,space_generation,record_id,version,kind,retired) SELECT team_id,shared_space_id,space_generation,record_id,version,kind,retired FROM ontology_record_revisions WHERE team_id=?::uuid`, team.ID).Error
	}))
}

func seedFeatureStorageProgress(t testing.TB, db *gorm.DB) {
	t.Helper()
	require.NoError(t, postgres.NewRLS().WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		var team, shared string
		var generation int64
		if err := tx.Raw(`SELECT team.id::text,space.id::text,space.generation FROM teams team
		 JOIN memory_spaces space ON space.team_id=team.id AND space.kind='team_shared'
		 WHERE team.name='progress-fixture'`).Row().Scan(&team, &shared, &generation); err != nil {
			return err
		}
		publication := uuid.NewString()
		if err := tx.Exec(`INSERT INTO ontology_catalog_heads(team_id,shared_space_id,space_generation,revision) VALUES(?::uuid,?::uuid,?,1)`, team, shared, generation).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO ontology_publications(team_id,shared_space_id,space_generation,publication_id,revision,operation_key,request_hash,origin,reason,result)
		 VALUES(?::uuid,?::uuid,?,?::uuid,1,'feature-storage-progress',?,'automatic','feature storage fixture','{}')`, team, shared, generation, publication, "sha256:"+strings.Repeat("a", 64)).Error; err != nil {
			return err
		}
		if err := insertLegacyRecords(tx, team, shared, generation, publication, legacyAfter); err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO ontology_record_heads(team_id,shared_space_id,space_generation,record_id,version,kind,retired)
		 SELECT team_id,shared_space_id,space_generation,record_id,version,kind,retired FROM ontology_record_revisions WHERE team_id=?::uuid AND publication_id=?::uuid`, team, publication).Error
	}))
}

// Fixed v2 records preserve nonempty conversion checkpoints and marker history
// on both sides of the evidence migration without importing the retired model.
const legacyBefore = `[{"id":"a702349c-2338-4076-95f3-facdf6f1a800","version":1,"kind":"topic","retired":false,"definition":{"key":"topic_0","label":"Topic 0","description":"synthetic volume"},"fingerprint":"sha256:d8b69554833ca1595979710c8a02da86799b7e36ffe31277a7aacaa0ba0eb3fd"},
{"id":"a702349c-2338-4076-95f3-facdf6f1a801","version":1,"kind":"topic","retired":false,"definition":{"key":"topic_1","label":"Topic 1","description":"synthetic volume"},"fingerprint":"sha256:f5798a17f7e46a231793314c3d61da4969d129cead45e69d87503ff2f1911dc7"}]`
const legacyAfter = `[{"id":"a702349c-2338-4076-95f3-facdf6f1a802","version":1,"kind":"topic","retired":false,"definition":{"key":"topic_0","label":"Topic 0","description":"synthetic volume"},"fingerprint":"sha256:d4c64fca78cb5f61aef5c7613de5ee2caf21bcd9ff0b2dbdb60b975f62acfd05"},
{"id":"a702349c-2338-4076-95f3-facdf6f1a803","version":1,"kind":"topic","retired":false,"definition":{"key":"topic_1","label":"Topic 1","description":"synthetic volume"},"fingerprint":"sha256:326dccbdaf2759e18245791edf8870c97cd61bd80ea51cb7c20b9e4717824da3"}]`

func insertLegacyRecords(tx *gorm.DB, team, shared string, generation int64, publication, data string) error {
	return tx.Exec(`INSERT INTO ontology_record_revisions(team_id,shared_space_id,space_generation,record_id,version,kind,publication_id,retired,body,fingerprint)
    SELECT ?::uuid,?::uuid,?,(body->>'id')::uuid,1,'topic',?::uuid,false,body,body->>'fingerprint' FROM jsonb_array_elements(?::jsonb) body`, team, shared, generation, publication, data).Error
}
