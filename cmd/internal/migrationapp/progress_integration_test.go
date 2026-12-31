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
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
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

func seedProgressMigration(t testing.TB, db *gorm.DB, recordCount int) {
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
		if err := insertProgressTopics(tx, team.ID.String(), shared, generation, publication, recordCount); err != nil {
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

func insertProgressTopics(tx *gorm.DB, team, shared string, generation int64, publication string, recordCount int) error {
	for offset := 0; offset < recordCount; offset += 500 {
		var records []topic.Record
		for i := offset; i < recordCount && i < offset+500; i++ {
			record := topic.Record{ID: uuid.NewString(), Version: 1, Kind: topic.Topic, Definition: &topic.Definition{Key: fmt.Sprintf("topic_%d", i), Label: fmt.Sprintf("Topic %d", i), Description: "synthetic volume"}}
			var err error
			record.Fingerprint, err = topic.RecordFingerprintWithAcceptedSources(record, nil)
			if err != nil {
				return err
			}
			records = append(records, record)
		}
		data, err := json.Marshal(records)
		if err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO ontology_record_revisions(team_id,shared_space_id,space_generation,record_id,version,kind,publication_id,retired,body,fingerprint)
    SELECT ?::uuid,?::uuid,?,(body->>'id')::uuid,1,'topic',?::uuid,false,body,body->>'fingerprint' FROM jsonb_array_elements(?::jsonb) body`, team, shared, generation, publication, string(data)).Error; err != nil {
			return err
		}
	}
	return nil
}
