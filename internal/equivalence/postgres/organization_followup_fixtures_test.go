//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func (f *equivalenceFixture) organizationEvidenceAt(t *testing.T, owner int, text, created, timezone string) contract.SourceHandle {
	t.Helper()
	metadata := map[string]any{}
	if timezone != "" {
		metadata["timezone"] = timezone
	}
	seed := f.organizationEvidence(t, owner, text, metadata)
	ingestID, fragmentID := uuid.NewString(), uuid.NewString()
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO knowledge_ingests
			(ingest_id,team_id,owner_profile_id,space_id,space_generation,request_hash,source_summary,status,metadata,created_at,updated_at,completed_at)
			SELECT ?::uuid,team_id,owner_profile_id,space_id,space_generation,request_hash,source_summary,status,metadata,?::timestamptz,?::timestamptz,?::timestamptz
			FROM knowledge_ingests WHERE team_id=?::uuid AND ingest_id=(SELECT ingest_id FROM evidence_fragments WHERE team_id=?::uuid AND fragment_id=?::uuid)`, ingestID, created, created, created, f.team, f.team, seed.ID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO evidence_fragments
			(fragment_id,team_id,ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash,source_type,authority,source_ref,labels,metadata,force_insert,created_at)
			SELECT ?::uuid,team_id,?::uuid,owner_profile_id,space_id,space_generation,0,content,content_hash,source_type,authority,source_ref,labels,metadata,true,?::timestamptz
			FROM evidence_fragments WHERE team_id=?::uuid AND fragment_id=?::uuid`, fragmentID, ingestID, created, f.team, seed.ID).Error
	}))
	_, err := f.knowledge.RetractEvidence(f.actor(owner, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[owner], EvidenceIDs: []string{seed.ID}, Reason: "replace timestamp fixture seed", IdempotencyKey: uuid.NewString(), RequestHash: testHash("replace timestamp fixture")})
	require.NoError(t, err)
	_, err = f.store.ReadSources(context.Background(), f.team, []contract.SourceHandle{seed})
	require.ErrorIs(t, err, contract.ErrSourceStale)
	return contract.SourceHandle{Kind: contract.EvidenceSource, ID: fragmentID, Version: 1}
}
