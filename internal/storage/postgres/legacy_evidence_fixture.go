//go:build integration

package postgres

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
)

// LegacyEvidenceItem retains the original identities and request metadata
// when a test needs to populate an archived schema before upgrading.
type LegacyEvidenceItem struct {
	Ingest, Item, Fragment                            uuid.UUID
	IdempotencyKey, RequestHash, SourceType, Metadata string
}

func (row LegacyEvidenceItem) Seed(t testing.TB, db *gorm.DB, key *domain.Credential, target domain.MemorySpaceKind, parts ...string) LegacyEvidenceItem {
	t.Helper()
	require.NotEmpty(t, parts)
	targetSpace, err := domain.ResolveMemoryWriteSpace(target, key.Scopes, key.MemorySpaces())
	require.NoError(t, err)
	team, owner, space, generation := key.TeamID, key.OwnerID, targetSpace.ID, targetSpace.Generation
	text := strings.Join(parts, "")
	if row.Ingest == uuid.Nil {
		row.Ingest, row.Item, row.Fragment = uuid.New(), uuid.New(), uuid.New()
		row.IdempotencyKey, row.RequestHash = row.Ingest.String(), knowledge.EvidenceContentHash(text)
		row.SourceType, row.Metadata = "manual", "{}"
	}
	ingest, item := row.Ingest, row.Item
	require.NoError(t, NewRLS().WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,space_id,space_generation,
 idempotency_key,request_hash,status,completed_at) VALUES(?,?,?,?,?,?,?,'completed',now())`,
			team, ingest, owner, space, generation, row.IdempotencyKey, row.RequestHash).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO remember_submitted_items(team_id,source_item_id,ingest_id,owner_profile_id,
 space_id,space_generation,submitted_index,content,content_hash,policy_version) VALUES(?,?,?,?,?,?,0,?,?,?)`,
			team, item, ingest, owner, space, generation, text, knowledge.EvidenceContentHash(text), knowledge.RememberPartitionPolicyVersion).Error; err != nil {
			return err
		}
		start := 0
		for index, part := range parts {
			fragment := row.Fragment
			if index != 0 {
				fragment = uuid.New()
			}
			// The archived fragment trigger inserts the matching occurrence.
			if err := tx.Exec(`INSERT INTO evidence_fragments(team_id,fragment_id,ingest_id,owner_profile_id,
 space_id,space_generation,evidence_index,content,content_hash,source_type,metadata) VALUES(?,?,?,?,?,?,?,?,?,?,?::jsonb)`,
				team, fragment, ingest, owner, space, generation, index, part, knowledge.EvidenceContentHash(part), row.SourceType, row.Metadata).Error; err != nil {
				return err
			}
			end := start + utf8.RuneCountInString(part)
			if err := tx.Exec(`INSERT INTO remember_item_partitions(team_id,source_item_id,owner_profile_id,
 space_id,space_generation,partition_index,occurrence_id,span_start,span_end) VALUES(?,?,?,?,?,?,?,?,?)`,
				team, item, owner, space, generation, index, fragment, start, end).Error; err != nil {
				return err
			}
			start = end
			result := tx.Exec(`INSERT INTO search_documents(team_id,owner_profile_id,space_id,space_generation,
 source_kind,source_id,source_version,embedding_contract_id,embedding_dimensions,search_state,
 document_text,document_hash,embedding,embedding_updated_at)
 SELECT ?,?,?,?,'evidence',?,1,embedding_contract_id,embedding_dimensions,'current',?,?,
 (ARRAY[1::real] || array_fill(0::real,ARRAY[embedding_dimensions-1]))::vector,now()
 FROM search_index_generations WHERE activation_state='active'`,
				team, owner, space, generation, fragment, strings.TrimSpace(part), SearchDocumentHash(part))
			if result.Error != nil {
				return result.Error
			}
			require.EqualValues(t, 1, result.RowsAffected)
		}
		return nil
	}))
	return row
}
